import { HttpException, Logger } from '@nestjs/common';
import type { Request } from 'express';

import { CircuitBreaker, CircuitOpenError } from './circuit-breaker';

export interface UpstreamOptions {
  readonly name: string;
  readonly baseUrl: string;
  /** The slice of the request budget this upstream is allowed to spend. */
  readonly timeoutMs: number;
  readonly breaker: CircuitBreaker;
}

/**
 * Narrows a parsed JSON body to something HttpException accepts.
 *
 * An upstream can return any JSON — a bare string, an array, null — and passing
 * that straight into HttpException produces a response shape the client's
 * problem+json parser cannot read.
 */
function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

export interface RawResponse {
  readonly status: number;
  readonly headers: Headers;
  readonly body: unknown;
}

export interface CallOptions {
  readonly method?: 'GET' | 'POST' | 'PATCH' | 'PUT' | 'DELETE';
  readonly body?: unknown;
  /** Correlation and identity headers are lifted from the inbound request. */
  readonly from?: Request;
  readonly extraHeaders?: Record<string, string>;
  /** Overrides the upstream default when a specific call needs more room. */
  readonly timeoutMs?: number;
}

/**
 * A typed HTTP client for one internal service, wrapped in a circuit breaker
 * and a deadline.
 *
 * Internal calls carry correlation and identity metadata so a trace survives
 * every hop, and so downstream services can re-authorize the action against the
 * resource rather than trusting the gateway's word for it.
 */
export class UpstreamClient {
  private readonly logger = new Logger(UpstreamClient.name);

  constructor(private readonly options: UpstreamOptions) {}

  get name(): string {
    return this.options.name;
  }

  breakerState(): string {
    return this.options.breaker.currentState();
  }

  /**
   * Calls the upstream. `fallback`, when given, converts a failure into a
   * degraded response — the difference between "the feed is chronological
   * today" and "the page is broken".
   */
  async call<T>(path: string, options: CallOptions = {}, fallback?: () => T): Promise<T> {
    return this.options.breaker.run(() => this.execute<T>(path, options), fallback);
  }

  /**
   * Calls the upstream and returns the status and headers alongside the body.
   *
   * Needed where a header is part of the contract rather than transport
   * detail — the auth proxy has to relay Set-Cookie in both directions, and a
   * body-only client silently drops the refresh token.
   *
   * A non-2xx response is returned rather than thrown, because the caller is
   * relaying it verbatim: identity-service's 401 is the client's 401.
   */
  async raw(path: string, options: CallOptions = {}): Promise<RawResponse> {
    return this.options.breaker.run(async () => {
      const controller = new AbortController();
      const timeout = setTimeout(
        () => controller.abort(),
        options.timeoutMs ?? this.options.timeoutMs,
      );

      try {
        const response = await fetch(`${this.options.baseUrl}${path}`, {
          method: options.method ?? 'GET',
          headers: this.headers(options),
          body: options.body === undefined ? undefined : JSON.stringify(options.body),
          signal: controller.signal,
        });

        const body: unknown =
          response.status === 204 ? undefined : await response.json().catch(() => undefined);

        // A 5xx counts as a breaker failure; a 4xx does not. Bad credentials
        // are not an unhealthy dependency, and tripping the breaker on them
        // would lock everyone out because some users typo their password.
        if (response.status >= 500) {
          throw new HttpException(
            isRecord(body) ? body : { detail: response.statusText },
            response.status,
          );
        }
        return { status: response.status, headers: response.headers, body };
      } catch (error) {
        if (error instanceof HttpException) {
          throw error;
        }
        if ((error as Error).name === 'AbortError') {
          throw new HttpException(
            {
              type: 'https://api.video-platform.app/errors/deadline-exceeded',
              title: 'Request took too long',
              status: 504,
              detail: `${this.options.name} did not respond in time.`,
            },
            504,
          );
        }
        throw new HttpException(
          {
            type: 'https://api.video-platform.app/errors/unavailable',
            title: 'Dependency unavailable',
            status: 503,
            detail: `${this.options.name} is not reachable.`,
          },
          503,
        );
      } finally {
        clearTimeout(timeout);
      }
    });
  }

  private async execute<T>(path: string, options: CallOptions): Promise<T> {
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), options.timeoutMs ?? this.options.timeoutMs);

    try {
      const response = await fetch(`${this.options.baseUrl}${path}`, {
        method: options.method ?? 'GET',
        headers: this.headers(options),
        body: options.body === undefined ? undefined : JSON.stringify(options.body),
        signal: controller.signal,
      });

      if (!response.ok) {
        // Preserve the upstream's problem+json rather than flattening every
        // failure to a 502: a 404 from video-service is a 404 to the client.
        const problem: unknown = await response.json().catch(() => undefined);
        throw new HttpException(
          isRecord(problem) ? problem : { detail: response.statusText },
          response.status,
        );
      }

      if (response.status === 204) {
        return undefined as T;
      }
      return (await response.json()) as T;
    } catch (error) {
      if (error instanceof HttpException || error instanceof CircuitOpenError) {
        throw error;
      }
      if ((error as Error).name === 'AbortError') {
        this.logger.warn({
          msg: 'upstream deadline exceeded',
          upstream: this.options.name,
          path,
          timeout_ms: options.timeoutMs ?? this.options.timeoutMs,
        });
        throw new HttpException(
          {
            type: 'https://api.video-platform.app/errors/deadline-exceeded',
            title: 'Request took too long',
            status: 504,
            detail: 'An upstream service did not respond in time.',
          },
          504,
        );
      }
      throw new HttpException(
        {
          type: 'https://api.video-platform.app/errors/unavailable',
          title: 'Dependency unavailable',
          status: 503,
          detail: `${this.options.name} is not reachable.`,
        },
        503,
      );
    } finally {
      clearTimeout(timeout);
    }
  }

  private headers(options: CallOptions): Record<string, string> {
    const headers: Record<string, string> = {
      'content-type': 'application/json',
      accept: 'application/json',
      ...options.extraHeaders,
    };

    const request = options.from;
    if (request) {
      // x-user-id is set by JwtAuthGuard after verifying the token, never
      // copied from the client. Downstream services trust it precisely because
      // the mesh guarantees it came from here.
      const userId = request.principal?.userId;
      if (userId) {
        headers['x-user-id'] = userId;
        headers['x-user-roles'] = request.principal?.role ?? 'viewer';
      }
      for (const name of ['x-request-id', 'traceparent', 'x-write-token', 'idempotency-key']) {
        const value = request.header(name);
        if (value) {
          headers[name] = value;
        }
      }
      const forwarded = request.header('x-forwarded-for');
      if (forwarded) {
        headers['x-forwarded-for'] = forwarded;
      }
    }
    return headers;
  }
}
