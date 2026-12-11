import {
  CanActivate,
  ExecutionContext,
  HttpException,
  HttpStatus,
  Inject,
  Injectable,
  Logger,
  SetMetadata,
} from '@nestjs/common';
import { Reflector } from '@nestjs/core';
import type { Request, Response } from 'express';

import { POLICIES, PolicyName, TokenBucket } from './token-bucket';

export const RATE_LIMIT_KEY = 'video-platform:rate-limit';

/** Applies a named policy to a route. Defaults to anonymous/authenticated by identity. */
export const RateLimit = (policy: PolicyName) => SetMetadata(RATE_LIMIT_KEY, policy);

export const SKIP_RATE_LIMIT_KEY = 'video-platform:skip-rate-limit';
export const SkipRateLimit = () => SetMetadata(SKIP_RATE_LIMIT_KEY, true);

export const TOKEN_BUCKET = Symbol('TOKEN_BUCKET');

@Injectable()
export class RateLimitGuard implements CanActivate {
  private readonly logger = new Logger(RateLimitGuard.name);

  constructor(
    @Inject(TOKEN_BUCKET) private readonly bucket: TokenBucket,
    private readonly reflector: Reflector,
  ) {}

  async canActivate(context: ExecutionContext): Promise<boolean> {
    if (context.getType() !== 'http') {
      return true;
    }

    const skip = this.reflector.getAllAndOverride<boolean>(SKIP_RATE_LIMIT_KEY, [
      context.getHandler(),
      context.getClass(),
    ]);
    if (skip) {
      return true;
    }

    const request = context.switchToHttp().getRequest<Request>();
    const response = context.switchToHttp().getResponse<Response>();

    const explicit = this.reflector.getAllAndOverride<PolicyName>(RATE_LIMIT_KEY, [
      context.getHandler(),
      context.getClass(),
    ]);

    const userId = request.header('x-user-id') ?? (request as { userId?: string }).userId;
    const policyName: PolicyName = explicit ?? (userId ? 'authenticated' : 'anonymous');
    const subject = this.subjectFor(request, userId);

    const result = await this.bucket.consume(`rl:${policyName}:${subject}`, POLICIES[policyName]);

    response.setHeader('X-RateLimit-Limit', result.limit);
    response.setHeader('X-RateLimit-Remaining', Math.max(result.remaining, 0));
    response.setHeader(
      'X-RateLimit-Reset',
      Math.ceil((Date.now() + result.resetAfterMs) / 1000),
    );

    if (result.failedOpen) {
      // Surfaced as a metric so a silent fail-open cannot hide a Redis outage —
      // see the rate-limiter section of docs/05-runbook.md.
      this.logger.warn({ msg: 'rate_limit_fail_open', policy: policyName, subject });
    }

    if (!result.allowed) {
      const retryAfterSeconds = Math.max(1, Math.ceil(result.resetAfterMs / 1000));
      response.setHeader('Retry-After', retryAfterSeconds);

      throw new HttpException(
        {
          type: 'https://api.video-platform.app/errors/rate-limited',
          title: 'Too many requests',
          status: HttpStatus.TOO_MANY_REQUESTS,
          detail: `Rate limit exceeded. Try again in ${retryAfterSeconds} seconds.`,
          instance: request.path,
          retry_after: retryAfterSeconds,
        },
        HttpStatus.TOO_MANY_REQUESTS,
      );
    }

    return true;
  }

  /**
   * Authenticated callers are limited per user, so a shared NAT or a office
   * network does not put everyone in one bucket. Anonymous callers fall back to
   * the client IP, which is the only stable identifier available.
   */
  private subjectFor(request: Request, userId: string | undefined): string {
    if (userId) {
      return `u:${userId}`;
    }

    // Only the leftmost X-Forwarded-For entry is meaningful, and only because
    // the Google load balancer appends the real client IP and strips anything a
    // client tried to inject. Trusting the whole header would let a caller pick
    // its own bucket.
    const forwarded = request.header('x-forwarded-for');
    const ip = forwarded ? forwarded.split(',')[0].trim() : request.ip;
    return `ip:${ip ?? 'unknown'}`;
  }
}
