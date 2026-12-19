package main

import (
	"context"
	"net/http"
	"os"
	"testing"
)

func TestCleanRelPathAccepts(t *testing.T) {
	for _, test := range []struct{ in, want string }{
		{"my.proto", "my.proto"},
		{"google/protobuf/empty.proto", "google/protobuf/empty.proto"},
		{"./nested/../my.proto", "my.proto"},
	} {
		got, err := cleanRelPath(test.in)
		if err != nil {
			t.Errorf("cleanRelPath(%q): unexpected error %v", test.in, err)
			continue
		}
		if got != test.want {
			t.Errorf("cleanRelPath(%q) = %q, want %q", test.in, got, test.want)
		}
	}
}

func TestCleanRelPathRejects(t *testing.T) {
	for _, in := range []string{
		"",
		"/etc/passwd.proto",
		"../escape.proto",
		"nested/../../escape.proto",
		`windows\my.proto`,
		"not-a-schema.txt",
		"weird:name.proto",
		"nul\x00.proto",
	} {
		if got, err := cleanRelPath(in); err == nil {
			t.Errorf("cleanRelPath(%q) = %q, want an error", in, got)
		}
	}
}

func TestEntryFilesDefaultsToEverythingSorted(t *testing.T) {
	got, err := entryFiles(nil, map[string]bool{"b.proto": true, "a.proto": true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 || got[0] != "a.proto" || got[1] != "b.proto" {
		t.Fatalf("entryFiles(nil, ...) = %v, want [a.proto b.proto]", got)
	}
}

func TestEntryFilesRejectsUnsupplied(t *testing.T) {
	if _, err := entryFiles([]string{"missing.proto"}, map[string]bool{"my.proto": true}); err == nil {
		t.Fatal("expected an error for an entry file that was not supplied")
	}
}

func TestParseDiagnostics(t *testing.T) {
	stderr := "my.proto:7:3: Expected \";\".\n" +
		"my.proto: Import \"nope.proto\" was not found or had errors.\n" +
		"my.proto:2:1: warning: Import unused.proto is unused.\n"

	got := parseDiagnostics(stderr)
	if len(got) != 3 {
		t.Fatalf("got %d diagnostics, want 3: %+v", len(got), got)
	}

	if got[0].File != "my.proto" || got[0].LineNumber != 7 || got[0].ColumnNumber != 3 ||
		got[0].Message != `Expected ";".` || !got[0].IsError {
		t.Errorf("positioned error parsed as %+v", got[0])
	}
	if got[1].LineNumber != 0 || !got[1].IsError ||
		got[1].Message != `Import "nope.proto" was not found or had errors.` {
		t.Errorf("unpositioned error parsed as %+v", got[1])
	}
	if got[2].IsError || got[2].LineNumber != 2 || got[2].Message != "Import unused.proto is unused." {
		t.Errorf("warning parsed as %+v", got[2])
	}
}

func TestParseDiagnosticsIgnoresBlankLines(t *testing.T) {
	if got := parseDiagnostics("\n\r\n  \n"); len(got) != 0 {
		t.Fatalf("got %+v, want none", got)
	}
}

// The rest only runs where protoc is actually installed — in the image, and on a dev box that has
// it on PATH. Everything above is pure string handling and runs anywhere.
func TestGenerateEndToEnd(t *testing.T) {
	if _, err := os.Stat(protocPath); err != nil {
		t.Skipf("no protoc at %s", protocPath)
	}

	schema := "syntax = \"proto3\";\npackage demo;\nmessage Person { string name = 1; }\n"

	response, status := generate(context.Background(), generateRequest{
		Language: "python",
		Files:    map[string]string{"my.proto": schema},
		Entry:    []string{"my.proto"},
	})
	if status != http.StatusOK {
		t.Fatalf("status %d, exception %q", status, response.Exception)
	}
	if len(response.Errors) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", response.Errors)
	}
	if len(response.Files) != 1 || response.Files[0].Name != "my_pb2.py" {
		t.Fatalf("generated %+v, want a single my_pb2.py", response.Files)
	}
}

// The site offers edition 2026 schemas, so the bundled protoc must accept them - and enforce what
// 2026 changes, since a schema the site rejects should not compile here either.
func TestGenerateEdition2026(t *testing.T) {
	if _, err := os.Stat(protocPath); err != nil {
		t.Skipf("no protoc at %s", protocPath)
	}

	valid := "edition = \"2026\";\npackage demo;\nexport message Parcel {\n  int32 weight_grams = 1;\n}\n"
	response, status := generate(context.Background(), generateRequest{
		Language: "csharp",
		Files:    map[string]string{"my.proto": valid},
		Entry:    []string{"my.proto"},
	})
	if status != http.StatusOK {
		t.Fatalf("status %d, exception %q", status, response.Exception)
	}
	if len(response.Errors) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", response.Errors)
	}
	if len(response.Files) == 0 {
		t.Fatal("generated nothing for an edition 2026 schema")
	}

	// STYLE2026: has_weight_grams beside weight_grams collides in other languages' generated code
	colliding := "edition = \"2026\";\npackage demo;\nmessage Parcel {\n  int32 weight_grams = 1;\n  bool has_weight_grams = 2;\n}\n"
	response, status = generate(context.Background(), generateRequest{
		Language: "csharp",
		Files:    map[string]string{"my.proto": colliding},
		Entry:    []string{"my.proto"},
	})
	if status != http.StatusOK {
		t.Fatalf("status %d, exception %q", status, response.Exception)
	}
	if len(response.Errors) == 0 {
		t.Fatal("expected the 2026 naming collision to be reported")
	}
}

func TestGenerateReportsSchemaErrors(t *testing.T) {
	if _, err := os.Stat(protocPath); err != nil {
		t.Skipf("no protoc at %s", protocPath)
	}

	response, status := generate(context.Background(), generateRequest{
		Language: "cpp",
		Files:    map[string]string{"my.proto": "syntax = \"proto3\";\nmessage Broken { string name = }\n"},
		Entry:    []string{"my.proto"},
	})
	if status != http.StatusOK {
		t.Fatalf("status %d, exception %q", status, response.Exception)
	}
	if len(response.Errors) == 0 {
		t.Fatal("expected diagnostics for a broken schema")
	}
	if response.Errors[0].LineNumber != 2 {
		t.Errorf("first diagnostic was %+v, want it on line 2", response.Errors[0])
	}
	// the caller's own file name, not wherever this service happened to write it
	if response.Errors[0].File != "my.proto" {
		t.Errorf("diagnostic file was %q, want my.proto", response.Errors[0].File)
	}
}

// The corpus exists so that a schema which compiles in the browser compiles here too. These are
// the imports protoc has no copy of: they resolve only from protobuf-net.Reflection's own files.
func TestGenerateResolvesCorpusImports(t *testing.T) {
	if _, err := os.Stat(corpusPath); err != nil {
		t.Skipf("no corpus at %s", corpusPath)
	}

	for _, imported := range []string{
		"google/type/money.proto",
		"google/api/annotations.proto",
		"protobuf-net/bcl.proto",
	} {
		schema := "syntax = \"proto3\";\nimport \"" + imported + "\";\nmessage P { string name = 1; }\n"

		response, status := generate(context.Background(), generateRequest{
			Language: "cpp",
			Files:    map[string]string{"my.proto": schema},
			Entry:    []string{"my.proto"},
		})
		if status != http.StatusOK {
			t.Errorf("%s: status %d, exception %q", imported, status, response.Exception)
			continue
		}
		for _, diagnostic := range response.Errors {
			if diagnostic.IsError {
				t.Errorf("%s: %+v", imported, diagnostic)
			}
		}
	}
}

// Where protoc and the corpus both have a file, protoc's own copy has to win: its generators are
// built against it, and a stale descriptor.proto is a confusing way to discover that.
func TestWellKnownTypesComeFromProtoc(t *testing.T) {
	if _, err := os.Stat(corpusPath); err != nil {
		t.Skipf("no corpus at %s", corpusPath)
	}

	args := includeArgs("/tmp")
	protoc, corpus := -1, -1
	for i := 0; i < len(args)-1; i++ {
		switch args[i+1] {
		case includePath:
			protoc = i
		case corpusPath:
			corpus = i
		}
	}
	if protoc < 0 || corpus < 0 {
		t.Fatalf("include arguments were %v", args)
	}
	if protoc > corpus {
		t.Errorf("include arguments put the corpus ahead of protoc's own: %v", args)
	}
}

func TestGenerateRejectsUnknownLanguage(t *testing.T) {
	response, status := generate(context.Background(), generateRequest{
		Language: "brainfuck",
		Files:    map[string]string{"my.proto": "syntax = \"proto3\";"},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", status)
	}
	if response.Exception == "" {
		t.Error("expected an exception explaining the rejection")
	}
}
