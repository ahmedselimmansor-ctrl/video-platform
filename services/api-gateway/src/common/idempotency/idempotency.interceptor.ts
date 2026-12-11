import {
  CallHandler,
  ConflictException,
  ExecutionContext,
  Inject,
  Injectable,
  Logger,
  NestInterceptor,
} from '@nestjs/common';
import type { Request, Response } from 'express';
import type Redis from 'ioredis';
import { createHash } from 'node:crypto';
import { catchError, concatMap, from, map, Observable, of, throwError } from 'rxjs';

export const REDIS_CLIENT = Symbol('REDIS_CLIENT');

interface IdempotencyRecord {
  status: number;
  body: unknown;
  requestHash: string;
  completedAt: string;
}

/**
 * Implements the Idempotency-Key protocol for mutating requests.
 *
 * The contract, from docs/01-system-design.md#idempotency-keys:
 *   unseen key      -> claim it, run the handler, store the response
 *   seen, complete  -> replay the stored response, do not re-run
 *   seen, in flight -> 409 with Retry-After
 *
 * Where the operation can express the constraint in its own database — a unique
 * index on (user_id, idempotency_key), as upload-service does — that is
 * strictly better, because it holds without a distributed lock. This covers
 * the operations that cannot.
 */
@Injectable()
export class IdempotencyInterceptor implements NestInterceptor {
  private readonly logger = new Logger(IdempotencyInterceptor.name);

  /** How long a completed response stays replayable. */
  private static readonly TTL_SECONDS = 24 * 60 * 60;

  /**
   * How long an in-flight claim survives a crashed pod. Too short and a slow
   * operation runs twice; too long and a crash blocks the client until it
   * expires. Sixty seconds comfortably exceeds our slowest mutating handler.
   */
  private static readonly LOCK_SECONDS = 60;

  constructor(@Inject(REDIS_CLIENT) private readonly redis: Redis) {}

  async intercept(context: ExecutionContext, next: CallHandler): Promise<Observable<unknown>> {
    if (context.getType() !== 'http') {
      return next.handle();
    }

    const request = context.switchToHttp().getRequest<Request>();
    const response = context.switchToHttp().getResponse<Response>();

    // Only unsafe methods need this. GET and DELETE are already idempotent by
    // definition, and adding a key to them buys nothing.
    if (request.method !== 'POST' && request.method !== 'PATCH') {
      return next.handle();
    }

    const key = request.header('idempotency-key');
    if (!key) {
      return next.handle();
    }

    const scope = `${request.userId ?? 'anon'}:${request.method}:${request.path}`;
    const redisKey = `idem:${scope}:${key}`;
    const requestHash = hashBody(request.body);

    const existing = await this.claim(redisKey, requestHash);

    if (existing === 'in_flight') {
      response.setHeader('Retry-After', '2');
      throw new ConflictException({
        type: 'https://api.video-platform.app/errors/idempotency-in-flight',
        title: 'Request already in progress',
        status: 409,
        detail: 'A request with this Idempotency-Key is still being processed.',
        instance: request.path,
        retry_after: 2,
      });
    }

    if (existing === 'mismatch') {
      throw new ConflictException({
        type: 'https://api.video-platform.app/errors/idempotency-key-reused',
        title: 'Idempotency key reused',
        status: 409,
        detail:
          'This Idempotency-Key was already used for a different request body. ' +
          'A key must identify one operation.',
        instance: request.path,
      });
    }

    if (existing && typeof existing === 'object') {
      this.logger.debug({ msg: 'replaying idempotent response', key });
      response.status(existing.status);
      response.setHeader('Idempotency-Replayed', 'true');
      return of(existing.body);
    }

    return next.handle().pipe(
      // concatMap, not tap: the response must not be emitted until the record
      // is stored. With tap the store is a floating promise, so a retry that
      // arrives in the intervening millisecond finds no record and re-executes
      // the operation — which is the exact thing this interceptor exists to
      // prevent. It costs one Redis round-trip on mutating requests only.
      concatMap((body: unknown) =>
        from(this.complete(redisKey, requestHash, response.statusCode, body)).pipe(
          map(() => body),
        ),
      ),
      catchError((error: unknown) =>
        // Release the claim so a transient failure can be retried immediately
        // rather than blocking the key for LOCK_SECONDS, then rethrow the
        // original error unchanged.
        from(this.release(redisKey)).pipe(concatMap(() => throwError(() => error))),
      ),
    );
  }

  private async release(redisKey: string): Promise<void> {
    await this.redis.del(redisKey).catch(() => undefined);
  }

  /**
   * Claims the key. SET NX is the whole lock: one winner, and no
   * read-then-write window for two concurrent requests to both pass.
   */
  private async claim(
    redisKey: string,
    requestHash: string,
  ): Promise<IdempotencyRecord | 'in_flight' | 'mismatch' | null> {
    try {
      const marker = JSON.stringify({ requestHash, status: 0 });
      const claimed = await this.redis.set(
        redisKey,
        marker,
        'EX',
        IdempotencyInterceptor.LOCK_SECONDS,
        'NX',
      );
      if (claimed === 'OK') {
        return null;
      }

      const raw = await this.redis.get(redisKey);
      if (!raw) {
        // Expired between the SET and the GET. Rare, and treating it as
        // in-flight is the safe reading — a replay is cheaper than a
        // double-apply.
        return 'in_flight';
      }

      const record = JSON.parse(raw) as IdempotencyRecord;
      if (record.requestHash && record.requestHash !== requestHash) {
        return 'mismatch';
      }
      return record.status === 0 ? 'in_flight' : record;
    } catch (error) {
      // Redis being down must not block writes. Losing idempotency for the
      // duration of an outage is a smaller problem than refusing every POST.
      this.logger.warn({ msg: 'idempotency_unavailable', error: (error as Error).message });
      return null;
    }
  }

  private async complete(
    redisKey: string,
    requestHash: string,
    status: number,
    body: unknown,
  ): Promise<void> {
    const record: IdempotencyRecord = {
      status,
      body,
      requestHash,
      completedAt: new Date().toISOString(),
    };
    await this.redis
      .set(redisKey, JSON.stringify(record), 'EX', IdempotencyInterceptor.TTL_SECONDS)
      .catch(() => undefined);
  }
}

/**
 * Binds the key to a specific payload, so a client that reuses a key for a
 * different operation gets an error rather than the wrong stored response.
 */
function hashBody(body: unknown): string {
  if (body === undefined || body === null) {
    return '';
  }
  return createHash('sha256').update(stableStringify(body)).digest('hex');
}

/**
 * Key order in JSON is not guaranteed across clients or serialisers, so the
 * hash has to be computed over a canonical form. Otherwise the same request
 * sent twice can hash differently and look like a reuse.
 */
function stableStringify(value: unknown): string {
  if (value === null || typeof value !== 'object') {
    return JSON.stringify(value) ?? 'null';
  }
  if (Array.isArray(value)) {
    return `[${value.map(stableStringify).join(',')}]`;
  }
  const entries = Object.entries(value as Record<string, unknown>)
    .filter(([, v]) => v !== undefined)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, v]) => `${JSON.stringify(k)}:${stableStringify(v)}`);
  return `{${entries.join(',')}}`;
}
