// Command protocd exposes protoc's built-in code generators over HTTP.
//
// It is deliberately small: take a set of .proto sources, shell out to protoc, hand back the
// generated files or the diagnostics. Nothing is stored, nothing is cached, nothing outlives the
// request — the temporary directory is removed before the response is written.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// The site posts one schema plus whatever imports it resolved locally, so these bounds are
	// generous by an order of magnitude; they exist to cap what a hostile caller can ask for.
	maxRequestBytes = 1 << 20
	maxFiles        = 64
	maxOutputBytes  = 8 << 20
	protocTimeout   = 15 * time.Second
)

// protoc's built-in generators, keyed by the language name the site sends. "csharp" here is
// Google's generator, producing Google.Protobuf types — a different thing from the C# the site
// generates locally through protobuf-net, and offered alongside it rather than instead of it.
var generators = map[string]string{
	"cpp":    "--cpp_out",
	"csharp": "--csharp_out",
	"java":   "--java_out",
	"kotlin": "--kotlin_out",
	"objc":   "--objc_out",
	"php":    "--php_out",
	"python": "--python_out",
	"ruby":   "--ruby_out",
}

type generateRequest struct {
	Language string            `json:"language"`
	Files    map[string]string `json:"files"`
	// The files to generate code for; the rest of Files are available only as imports. Defaults
	// to every file, which is rarely what the caller wants once imports are in play.
	Entry []string `json:"entry"`
}

type generatedFile struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

// Mirrors the site's SchemaError, so protoc's diagnostics land in the same editor gutter as
// protobuf-net's. Length and ErrorNumber are always zero: protoc reports neither.
type diagnostic struct {
	IsError      bool   `json:"isError"`
	LineNumber   int    `json:"lineNumber"`
	ColumnNumber int    `json:"columnNumber"`
	Length       int    `json:"length"`
	Message      string `json:"message"`
	ErrorNumber  int    `json:"errorNumber"`
	File         string `json:"file"`
}

type generateResponse struct {
	Files     []generatedFile `json:"files"`
	Errors    []diagnostic    `json:"errors"`
	Exception string          `json:"exception,omitempty"`
}

var (
	protocPath  = envOr("PROTOC", "/opt/protoc/bin/protoc")
	includePath = envOr("PROTOC_INCLUDE", "/opt/protoc/include")
	corpusPath  = envOr("PROTOC_CORPUS", "/opt/corpus")
	// what the corpus was taken from, for the service description; set by the image build
	corpusVersion = os.Getenv("PROTOC_CORPUS_VERSION")
)

// The include path protoc searches, in order: the files the caller supplied, then protoc's own
// well-known types, then the corpus that protobuf-net.Reflection embeds.
//
// The ordering is the whole point. protobuf-net.dev resolves imports in the browser from that
// corpus, so anything importable there has to be importable here or the two modes disagree — but
// where the two overlap (google/protobuf/**) protoc's own copy has to win, because its generators
// are entitled to the descriptor.proto that matches the compiler they were built with.
func includeArgs(source string) []string {
	args := []string{"-I", source, "-I", includePath}
	if info, err := os.Stat(corpusPath); err == nil && info.IsDir() {
		args = append(args, "-I", corpusPath)
	}
	return args
}

func main() {
	version := protocVersion()
	log.Printf("protocd starting: %s (%s)", protocPath, version)

	mux := http.NewServeMux()
	mux.HandleFunc("/generate", handleGenerate)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/plain")
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"service":   "protocd",
			"protoc":    version,
			"corpus":    corpusVersion,
			"languages": languageNames(),
		})
	})

	server := &http.Server{
		Addr:              ":" + envOr("PORT", "8080"),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
	}
	log.Fatal(server.ListenAndServe())
}

func handleGenerate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, generateResponse{Exception: "POST only"})
		return
	}

	var request generateRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes)).Decode(&request); err != nil {
		writeJSON(w, http.StatusBadRequest, generateResponse{Exception: "could not read request: " + err.Error()})
		return
	}

	response, status := generate(r.Context(), request)
	writeJSON(w, status, response)
}

func generate(ctx context.Context, request generateRequest) (generateResponse, int) {
	flag, ok := generators[request.Language]
	if !ok {
		return generateResponse{Exception: "unknown language: " + request.Language}, http.StatusBadRequest
	}
	if len(request.Files) == 0 {
		return generateResponse{Exception: "no files supplied"}, http.StatusBadRequest
	}
	if len(request.Files) > maxFiles {
		return generateResponse{Exception: "too many files"}, http.StatusBadRequest
	}

	root, err := os.MkdirTemp("", "protoc-")
	if err != nil {
		return generateResponse{Exception: "could not allocate a working directory"}, http.StatusInternalServerError
	}
	defer func() { _ = os.RemoveAll(root) }()

	source := filepath.Join(root, "source")
	output := filepath.Join(root, "output")
	if err := os.MkdirAll(output, 0o755); err != nil {
		return generateResponse{Exception: err.Error()}, http.StatusInternalServerError
	}

	supplied := make(map[string]bool, len(request.Files))
	for name, text := range request.Files {
		clean, err := cleanRelPath(name)
		if err != nil {
			return generateResponse{Exception: "bad file name " + strconv.Quote(name) + ": " + err.Error()}, http.StatusBadRequest
		}
		full := filepath.Join(source, filepath.FromSlash(clean))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return generateResponse{Exception: err.Error()}, http.StatusInternalServerError
		}
		if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
			return generateResponse{Exception: err.Error()}, http.StatusInternalServerError
		}
		supplied[clean] = true
	}

	entry, err := entryFiles(request.Entry, supplied)
	if err != nil {
		return generateResponse{Exception: err.Error()}, http.StatusBadRequest
	}

	// "." rather than the temporary directory, with protoc run from inside it: protoc echoes
	// import paths back in its diagnostics exactly as it resolved them, and the caller should get
	// the file name they sent rather than a path on this machine.
	args := append(includeArgs("."), flag+"="+output)
	args = append(args, entry...)

	ctx, cancel := context.WithTimeout(ctx, protocTimeout)
	defer cancel()

	command := exec.CommandContext(ctx, protocPath, args...)
	command.Dir = source
	var stderr strings.Builder
	command.Stderr = &stderr
	runErr := command.Run()

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return generateResponse{Exception: "protoc timed out after " + protocTimeout.String()}, http.StatusOK
	}

	diagnostics := parseDiagnostics(stderr.String())
	if runErr != nil {
		// a failed run with nothing parseable on stderr is a fault here, not in the schema
		if len(diagnostics) == 0 {
			return generateResponse{Exception: "protoc failed: " + runErr.Error()}, http.StatusInternalServerError
		}
		return generateResponse{Files: []generatedFile{}, Errors: diagnostics}, http.StatusOK
	}

	files, err := collectOutput(output)
	if err != nil {
		return generateResponse{Errors: diagnostics, Exception: err.Error()}, http.StatusOK
	}
	return generateResponse{Files: files, Errors: diagnostics}, http.StatusOK
}

// entryFiles resolves which files protoc is asked to generate for. Everything else that was
// supplied stays on the include path as an import and produces no output of its own.
func entryFiles(requested []string, supplied map[string]bool) ([]string, error) {
	if len(requested) == 0 {
		names := make([]string, 0, len(supplied))
		for name := range supplied {
			names = append(names, name)
		}
		sort.Strings(names)
		return names, nil
	}

	names := make([]string, 0, len(requested))
	for _, name := range requested {
		clean, err := cleanRelPath(name)
		if err != nil {
			return nil, errors.New("bad entry file " + strconv.Quote(name) + ": " + err.Error())
		}
		if !supplied[clean] {
			return nil, errors.New("entry file was not supplied: " + clean)
		}
		names = append(names, clean)
	}
	return names, nil
}

// cleanRelPath keeps callers inside the temporary source directory. protoc itself would reject
// most of this, but the files are written to disk before protoc ever sees them.
func cleanRelPath(name string) (string, error) {
	if name == "" {
		return "", errors.New("empty")
	}
	if strings.ContainsAny(name, "\x00\\") {
		return "", errors.New("must use / and no control characters")
	}
	if path.IsAbs(name) {
		return "", errors.New("must be relative")
	}
	clean := path.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, "../") || clean == "." {
		return "", errors.New("must stay within the request")
	}
	if !strings.HasSuffix(clean, ".proto") {
		return "", errors.New("must be a .proto file")
	}
	// a colon would be read as part of protoc's own diagnostic format on the way back out
	if strings.Contains(clean, ":") {
		return "", errors.New("must not contain a colon")
	}
	return clean, nil
}

func collectOutput(root string) ([]generatedFile, error) {
	files := make([]generatedFile, 0, 8)
	total := 0

	err := filepath.WalkDir(root, func(current string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(current)
		if err != nil {
			return err
		}
		total += len(data)
		if total > maxOutputBytes {
			return errors.New("generated output was too large to return")
		}
		name, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		files = append(files, generatedFile{Name: filepath.ToSlash(name), Text: string(data)})
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return files, nil
}

// protoc reports `file:line:column: message`, or `file: message` when it has no position — a
// missing import, say. Lines matching neither are still worth showing, just without a position.
var diagnosticPattern = regexp.MustCompile(`^([^:]+):(?:(\d+):(\d+):)?\s*(.*)$`)

func parseDiagnostics(stderr string) []diagnostic {
	diagnostics := make([]diagnostic, 0, 4)

	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}

		match := diagnosticPattern.FindStringSubmatch(line)
		if match == nil {
			diagnostics = append(diagnostics, diagnostic{IsError: true, Message: line})
			continue
		}

		message := strings.TrimSpace(match[4])
		isError := true
		if rest, found := strings.CutPrefix(message, "warning:"); found {
			message, isError = strings.TrimSpace(rest), false
		}

		lineNumber, _ := strconv.Atoi(match[2])
		columnNumber, _ := strconv.Atoi(match[3])
		diagnostics = append(diagnostics, diagnostic{
			IsError:      isError,
			LineNumber:   lineNumber,
			ColumnNumber: columnNumber,
			Message:      message,
			File:         match[1],
		})
	}
	return diagnostics
}

func protocVersion() string {
	output, err := exec.Command(protocPath, "--version").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(output))
}

func languageNames() []string {
	names := make([]string, 0, len(generators))
	for name := range generators {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		log.Printf("could not write response: %v", err)
	}
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
