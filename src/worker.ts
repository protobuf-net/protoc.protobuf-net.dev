import { Container, getContainer } from '@cloudflare/containers';
import { MARK_SVG } from './icon';

/**
 * The rate limiting binding. Not described by @cloudflare/workers-types, so it is spelled out
 * here rather than cast away at the call site.
 */
interface RateLimiter {
  limit(options: { key: string }): Promise<{ success: boolean }>;
}

export interface Env {
  PROTOC: DurableObjectNamespace<ProtocContainer>;
  RATE_LIMIT: RateLimiter;
}

export class ProtocContainer extends Container<Env> {
  defaultPort = 8080;
  /**
   * Billing runs while the container is awake, not while it is working, so this is the dial that
   * decides the bill. A minute keeps a run of edits warm and costs an idle visitor nothing; the
   * price is a second or two of cold start for anyone who pauses longer than that.
   */
  sleepAfter = '1m';
  /** protoc resolves every import from the request or from its own bundled well-known types. */
  enableInternet = false;
}

/**
 * One named instance serves everything. The work is stateless, so the name is arbitrary — but
 * pinning it means one warm container rather than several, which is what the billing rewards.
 * If throughput ever matters more than cost, this is a `getRandom(env.PROTOC, n)` away.
 */
const INSTANCE = 'protoc';

/** Generous next to a hand-written schema, and the same cap the container enforces for itself. */
const MAX_BODY_BYTES = 1 << 20;

const ALLOWED_ORIGINS = new Set([
  'https://protobuf-net.dev',
  'https://www.protobuf-net.dev',
  'https://protobuf-net.github.io',
]);

/** Vite serves the site on :5180 in development, but the port is not worth being precious about. */
const LOCALHOST = /^http:\/\/localhost:\d+$/;

/**
 * This host supports one site; there is nothing here worth indexing or crawling.
 *
 * The header carries this, not robots.txt. Cloudflare's managed robots.txt prepends its own
 * `User-agent: *` group allowing everything, and a crawler merging two matching groups takes the
 * least restrictive rule — so the file below asks for something it cannot get on this zone.
 * `noindex` is the stronger instruction anyway: `Disallow` only asks a crawler not to fetch, and a
 * URL nobody fetches can still be indexed from a link to it.
 */
const QUIET = { 'x-robots-tag': 'noindex, nofollow' };

export default {
  async fetch(request: Request, env: Env): Promise<Response> {
    // applied here rather than per route, so a route added later cannot quietly omit it
    const response = await route(request, env);
    for (const [name, value] of Object.entries(QUIET)) response.headers.set(name, value);
    return response;
  },
} satisfies ExportedHandler<Env>;

async function route(request: Request, env: Env): Promise<Response> {
  const cors = corsHeaders(request.headers.get('origin'));
  const url = new URL(request.url);

  if (request.method === 'OPTIONS') {
    return new Response(null, { status: 204, headers: cors });
  }
  if (url.pathname === '/' && request.method === 'GET') {
    return describe(request, cors);
  }
  // Browsers ask for /favicon.ico whether or not anything links to one, so answering is simply
  // tidier than a 404 in the logs. The content type is what a browser goes on, not the
  // extension, so one SVG serves both names.
  if (url.pathname === '/favicon.ico' || url.pathname === '/favicon.svg') {
    return new Response(MARK_SVG, {
      status: 200,
      headers: {
        ...cors,
        'content-type': 'image/svg+xml',
        'cache-control': 'public, max-age=86400',
      },
    });
  }
  if (url.pathname === '/robots.txt') {
    return new Response('User-agent: *\nDisallow: /\n', {
      status: 200,
      headers: { ...cors, ...QUIET, 'content-type': 'text/plain; charset=utf-8' },
    });
  }
  if (url.pathname !== '/generate') {
    return problem(404, 'not found: only POST /generate exists here', cors);
  }
  if (request.method !== 'POST') {
    return problem(405, 'POST only', cors);
  }

  const declared = Number(request.headers.get('content-length') ?? '0');
  if (declared > MAX_BODY_BYTES) {
    return problem(413, 'that schema is larger than this service accepts', cors);
  }

  // Keyed on the caller, not the path: the point is to stop one client monopolising the single
  // container instance, and every request lands on the same path anyway.
  const { success } = await env.RATE_LIMIT.limit({
    key: request.headers.get('cf-connecting-ip') ?? 'anonymous',
  });
  if (!success) {
    return problem(429, 'too many requests — wait a moment and try again', cors);
  }

  const body = await request.text();
  if (body.length > MAX_BODY_BYTES) {
    return problem(413, 'that schema is larger than this service accepts', cors);
  }

  let response: Response;
  try {
    response = await getContainer(env.PROTOC, INSTANCE).fetch(
      new Request('http://protocd/generate', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body,
      }),
    );
  } catch (error) {
    // A container that will not start is this service's problem, not the caller's schema
    return problem(502, `the protoc service is unavailable: ${String(error)}`, cors);
  }

  const result = new Response(response.body, response);
  for (const [name, value] of Object.entries(cors)) result.headers.set(name, value);
  result.headers.set('cache-control', 'no-store');
  return result;
}

function corsHeaders(origin: string | null): Record<string, string> {
  const headers: Record<string, string> = {
    'access-control-allow-methods': 'POST, GET, OPTIONS',
    'access-control-allow-headers': 'content-type',
    'access-control-max-age': '86400',
    vary: 'origin',
  };
  // No origin at all is curl or another server; CORS has nothing to say about those, and the
  // request is served either way.
  if (origin && (ALLOWED_ORIGINS.has(origin) || LOCALHOST.test(origin))) {
    headers['access-control-allow-origin'] = origin;
  }
  return headers;
}

/** Errors carry the same shape as a generate response, so one client path handles both. */
function problem(status: number, message: string, cors: Record<string, string>): Response {
  return json(status, { files: [], errors: [], exception: message }, cors);
}

function json(status: number, body: unknown, cors: Record<string, string>): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { ...cors, 'content-type': 'application/json', 'cache-control': 'no-store' },
  });
}

/**
 * Somebody will type the hostname into a browser, so it should say what it belongs to — and
 * nothing else. Documenting the endpoint here would only help whoever is not using it through the
 * site. Served from the Worker rather than the container, so idle curiosity pays for no cold start.
 */
function describe(request: Request, cors: Record<string, string>): Response {
  const headers = { ...cors, ...QUIET };

  if (!request.headers.get('accept')?.includes('text/html')) {
    return new Response('Supports protobuf-net.dev.\n', {
      status: 200,
      headers: { ...headers, 'content-type': 'text/plain; charset=utf-8' },
    });
  }
  return new Response(
    `<!doctype html><meta charset="utf-8"><title>protoc.protobuf-net.dev</title>
<link rel="icon" href="/favicon.svg" type="image/svg+xml">
<style>body{font:16px/1.5 system-ui,sans-serif;margin:6rem auto;max-width:32rem;padding:0 1rem}
@media(prefers-color-scheme:dark){body{background:#18181b;color:#e4e4e7}a{color:#7dd3fc}}</style>
<p>Supports <a href="https://protobuf-net.dev">protobuf-net.dev</a>.</p>`,
    { status: 200, headers: { ...headers, 'content-type': 'text/html; charset=utf-8' } },
  );
}
