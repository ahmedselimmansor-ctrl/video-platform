import {
  CanActivate,
  ExecutionContext,
  ForbiddenException,
  Injectable,
  SetMetadata,
} from '@nestjs/common';
import { Reflector } from '@nestjs/core';
import type { Request } from 'express';

export const SCOPES_KEY = 'video-platform:scopes';

/** Requires every listed scope. */
export const RequireScopes = (...scopes: string[]) => SetMetadata(SCOPES_KEY, scopes);

/**
 * Coarse scope enforcement at the edge.
 *
 * This is a cheap first filter, not the authorization decision. Whether *this*
 * user may modify *that* video is a question only the service that owns the
 * video can answer, and it re-checks. A gateway-only check would mean a
 * compromised gateway is a full authorization bypass.
 */
@Injectable()
export class ScopesGuard implements CanActivate {
  constructor(private readonly reflector: Reflector) {}

  canActivate(context: ExecutionContext): boolean {
    const required = this.reflector.getAllAndOverride<string[]>(SCOPES_KEY, [
      context.getHandler(),
      context.getClass(),
    ]);
    if (!required?.length) {
      return true;
    }

    const request = context.switchToHttp().getRequest<Request>();
    const principal = request.principal;
    if (!principal) {
      throw new ForbiddenException('Not permitted');
    }

    const granted = new Set(principal.scopes);
    // admin:* is the one wildcard, and it is deliberate: an admin holds every
    // scope, and enumerating them at every call site would rot.
    if (granted.has('admin:*')) {
      return true;
    }

    const missing = required.filter((scope) => !granted.has(scope));
    if (missing.length > 0) {
      throw new ForbiddenException('Not permitted');
    }
    return true;
  }
}
