import {
  ArgumentsHost,
  Catch,
  ExceptionFilter,
  HttpException,
  HttpStatus,
  Logger,
} from '@nestjs/common';
import type { Request, Response } from 'express';

interface ProblemDocument {
  type: string;
  title: string;
  status: number;
  detail?: string;
  instance?: string;
  trace_id?: string;
  errors?: Record<string, string>;
  retry_after?: number;
}

const TYPE_BASE = 'https://api.video-platform.app/errors/';

/**
 * Renders every error as RFC 9457 problem+json, matching what the Go, JVM and
 * Python services return. One error vocabulary end to end means a failure that
 * starts in a Go service reaches the browser with the same machine-readable
 * `type` it had at the source.
 */
@Catch()
export class ProblemExceptionFilter implements ExceptionFilter {
  private readonly logger = new Logger(ProblemExceptionFilter.name);

  catch(exception: unknown, host: ArgumentsHost): void {
    const ctx = host.switchToHttp();
    const request = ctx.getRequest<Request>();
    const response = ctx.getResponse<Response>();

    const problem = this.toProblem(exception, request);

    if (problem.status >= 500) {
      // Log the cause; return none of it. An unexpected exception must never
      // serialise internals to a client.
      this.logger.error({
        msg: 'request failed',
        method: request.method,
        path: request.path,
        error: exception instanceof Error ? exception.stack : String(exception),
      });
    }

    response.status(problem.status);
    response.setHeader('Content-Type', 'application/problem+json');
    if (problem.retry_after) {
      response.setHeader('Retry-After', String(problem.retry_after));
    }
    response.json(problem);
  }

  private toProblem(exception: unknown, request: Request): ProblemDocument {
    const traceId = request.header('x-request-id') ?? undefined;

    if (exception instanceof HttpException) {
      const status = exception.getStatus();
      const payload = exception.getResponse();

      // Guards and interceptors throw fully-formed problem documents; pass
      // those through untouched rather than re-deriving them.
      if (isProblemDocument(payload)) {
        return { ...payload, instance: payload.instance ?? request.path, trace_id: traceId };
      }

      const detail =
        typeof payload === 'string'
          ? payload
          : ((payload as { message?: string | string[] })?.message ?? exception.message);

      return {
        type: TYPE_BASE + slugFor(status),
        title: titleFor(status),
        status,
        detail: Array.isArray(detail) ? detail.join('; ') : detail,
        instance: request.path,
        trace_id: traceId,
        errors: extractFieldErrors(payload),
      };
    }

    return {
      type: TYPE_BASE + 'internal',
      title: 'Internal server error',
      status: HttpStatus.INTERNAL_SERVER_ERROR,
      detail: 'Something went wrong on our side.',
      instance: request.path,
      trace_id: traceId,
    };
  }
}

function isProblemDocument(value: unknown): value is ProblemDocument {
  return (
    typeof value === 'object' &&
    value !== null &&
    'type' in value &&
    'title' in value &&
    'status' in value
  );
}

/**
 * Extracts class-validator's field messages so a form can highlight the exact
 * inputs that failed instead of showing one lumped string.
 */
function extractFieldErrors(payload: unknown): Record<string, string> | undefined {
  if (typeof payload !== 'object' || payload === null) {
    return undefined;
  }
  const message = (payload as { message?: unknown }).message;
  if (!Array.isArray(message)) {
    return undefined;
  }

  const errors: Record<string, string> = {};
  for (const entry of message) {
    if (typeof entry !== 'string') continue;
    const field = entry.split(' ')[0];
    errors[field] ??= entry;
  }
  return Object.keys(errors).length > 0 ? errors : undefined;
}

function slugFor(status: number): string {
  switch (status) {
    case 400:
      return 'bad-request';
    case 401:
      return 'unauthorized';
    case 403:
      return 'forbidden';
    case 404:
      return 'not-found';
    case 409:
      return 'conflict';
    case 413:
      return 'payload-too-large';
    case 415:
      return 'unsupported-media-type';
    case 422:
      return 'validation-failed';
    case 429:
      return 'rate-limited';
    case 503:
      return 'unavailable';
    case 504:
      return 'deadline-exceeded';
    default:
      return status >= 500 ? 'internal' : 'bad-request';
  }
}

function titleFor(status: number): string {
  switch (status) {
    case 400:
      return 'Malformed request';
    case 401:
      return 'Authentication required';
    case 403:
      return 'Not permitted';
    case 404:
      return 'Resource not found';
    case 409:
      return 'Conflicting state';
    case 413:
      return 'Payload too large';
    case 415:
      return 'Unsupported media type';
    case 422:
      return 'Validation failed';
    case 429:
      return 'Too many requests';
    case 503:
      return 'Dependency unavailable';
    case 504:
      return 'Request took too long';
    default:
      return status >= 500 ? 'Internal server error' : 'Request failed';
  }
}
