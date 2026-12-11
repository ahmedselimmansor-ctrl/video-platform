/**
 * Typed API client.
 *
 * Two behaviours here are worth the code they cost: transparent token refresh
 * (so an expired access token never surfaces to a component) and structured
 * problem+json errors (so UI can switch on a stable `type` rather than parsing
 * a message).
 */

export interface Problem {
  type: string;
  title: string;
  status: number;
  detail?: string;
  instance?: string;
  trace_id?: string;
  errors?: Record<string, string>;
  retry_after?: number;
}

export class ApiError extends Error {
  constructor(readonly problem: Problem) {
    super(problem.detail ?? problem.title);
    this.name = 'ApiError';
  }

  /** Stable identifier, e.g. "quota-exceeded". Safe to switch on. */
  get reason(): string {
    return this.problem.type.split('/').pop() ?? 'unknown';
  }

  get isRetryable(): boolean {
    return this.problem.status >= 500 || this.problem.status === 429;
  }

  fieldError(field: string): string | undefined {
    return this.problem.errors?.[field];
  }
}

const BASE_URL = process.env.NEXT_PUBLIC_API_URL ?? 'http://localhost:3000';

let accessToken: string | null = null;
let refreshInFlight: Promise<string | null> | null = null;

export function setAccessToken(token: string | null): void {
  accessToken = token;
}

export function getAccessToken(): string | null {
  return accessToken;
}

/**
 * Refreshes the access token, collapsing concurrent attempts.
 *
 * Without the shared promise, a page that fires five queries at once on an
 * expired token would send five refresh requests. Rotation means four of them
 * present an already-spent token, the server treats that as theft, and the
 * user is signed out for loading a page.
 */
async function refreshAccessToken(): Promise<string | null> {
  refreshInFlight ??= (async () => {
    try {
      const response = await fetch(`${BASE_URL}/v1/auth/refresh`, {
        method: 'POST',
        // The refresh token is an httpOnly cookie; JavaScript never sees it.
        credentials: 'include',
      });
      if (!response.ok) {
        accessToken = null;
        return null;
      }
      const body = (await response.json()) as { accessToken: string };
      accessToken = body.accessToken;
      return accessToken;
    } finally {
      refreshInFlight = null;
    }
  })();

  return refreshInFlight;
}

export interface RequestOptions extends Omit<RequestInit, 'body'> {
  body?: unknown;
  /** Sent as Idempotency-Key. Required by the API for creating POSTs. */
  idempotencyKey?: string;
  /** Echoed as X-Write-Token for read-your-writes. */
  writeToken?: string;
  /** Internal: prevents an infinite refresh loop. */
  _retried?: boolean;
}

export async function apiFetch<T>(path: string, options: RequestOptions = {}): Promise<T> {
  const { body, idempotencyKey, writeToken, _retried, ...init } = options;

  const headers = new Headers(init.headers);
  headers.set('Accept', 'application/json');
  if (body !== undefined) {
    headers.set('Content-Type', 'application/json');
  }
  if (accessToken) {
    headers.set('Authorization', `Bearer ${accessToken}`);
  }
  if (idempotencyKey) {
    headers.set('Idempotency-Key', idempotencyKey);
  }
  if (writeToken) {
    headers.set('X-Write-Token', writeToken);
  }

  const response = await fetch(`${BASE_URL}${path}`, {
    ...init,
    headers,
    credentials: 'include',
    body: body === undefined ? undefined : JSON.stringify(body),
  });

  // One retry, and only after a successful refresh — otherwise a genuinely
  // unauthorised request loops.
  if (response.status === 401 && !_retried) {
    const token = await refreshAccessToken();
    if (token) {
      return apiFetch<T>(path, { ...options, _retried: true });
    }
  }

  if (!response.ok) {
    throw new ApiError(await parseProblem(response));
  }

  if (response.status === 204) {
    return undefined as T;
  }
  return (await response.json()) as T;
}

async function parseProblem(response: Response): Promise<Problem> {
  try {
    const body = (await response.json()) as Partial<Problem>;
    return {
      type: body.type ?? 'https://api.video-platform.app/errors/unknown',
      title: body.title ?? response.statusText,
      status: body.status ?? response.status,
      detail: body.detail,
      instance: body.instance,
      trace_id: body.trace_id,
      errors: body.errors,
      retry_after: body.retry_after,
    };
  } catch {
    // A non-JSON error body means something failed before our services did —
    // a proxy, the LB, or a network fault.
    return {
      type: 'https://api.video-platform.app/errors/unknown',
      title: response.statusText || 'Request failed',
      status: response.status,
    };
  }
}

/** Generates the Idempotency-Key for a create request. */
export function newIdempotencyKey(): string {
  return crypto.randomUUID();
}
