import {
  CanActivate,
  ExecutionContext,
  Injectable,
  Logger,
  SetMetadata,
  UnauthorizedException,
} from '@nestjs/common';
import { ConfigService } from '@nestjs/config';
import { Reflector } from '@nestjs/core';
import type { Request } from 'express';
import { createRemoteJWKSet, jwtVerify, type JWTPayload } from 'jose';

export const PUBLIC_KEY = 'video-platform:public';
/** Marks a route as reachable without a token. */
export const Public = () => SetMetadata(PUBLIC_KEY, true);

export const OPTIONAL_AUTH_KEY = 'video-platform:optional-auth';
/** Marks a route that works anonymously but personalises when a token is present. */
export const OptionalAuth = () => SetMetadata(OPTIONAL_AUTH_KEY, true);

export interface Principal {
  readonly userId: string;
  readonly role: string;
  readonly scopes: readonly string[];
  readonly jti: string;
  readonly handle?: string;
}

declare module 'express' {
  interface Request {
    principal?: Principal;
    userId?: string;
  }
}

/**
 * Verifies the access token at the edge.
 *
 * Verification is **local**, against a cached JWKS. That is the entire reason
 * access tokens are JWTs: the common request pays no network hop for auth. The
 * cost is that a JWT cannot be recalled before it expires, which is why the
 * lifetime is 15 minutes and why a revocation set exists for force-logout.
 */
@Injectable()
export class JwtAuthGuard implements CanActivate {
  private readonly logger = new Logger(JwtAuthGuard.name);
  private readonly jwks: ReturnType<typeof createRemoteJWKSet>;
  private readonly issuer: string;
  private readonly audience: string;

  constructor(
    private readonly reflector: Reflector,
    config: ConfigService,
  ) {
    this.issuer = config.getOrThrow<string>('TOKEN_ISSUER');
    this.audience = config.getOrThrow<string>('TOKEN_AUDIENCE');

    this.jwks = createRemoteJWKSet(new URL(config.getOrThrow<string>('JWKS_URL')), {
      // Cache aggressively: the signing key rotates on the order of months, and
      // fetching it per request would defeat local verification entirely.
      cacheMaxAge: 10 * 60 * 1000,
      // But do allow a refetch when an unknown kid appears, so a key rotation
      // does not require a gateway restart.
      cooldownDuration: 30 * 1000,
      timeoutDuration: 3000,
    });
  }

  async canActivate(context: ExecutionContext): Promise<boolean> {
    if (context.getType() !== 'http') {
      return true;
    }

    const request = context.switchToHttp().getRequest<Request>();

    // Strip any inbound identity headers before anything else runs. Downstream
    // services trust x-user-id because the mesh guarantees it came from us — if
    // a client could set it, that trust would be a full authentication bypass.
    delete request.headers['x-user-id'];
    delete request.headers['x-user-roles'];

    const isPublic = this.reflector.getAllAndOverride<boolean>(PUBLIC_KEY, [
      context.getHandler(),
      context.getClass(),
    ]);
    const isOptional = this.reflector.getAllAndOverride<boolean>(OPTIONAL_AUTH_KEY, [
      context.getHandler(),
      context.getClass(),
    ]);

    const token = extractBearerToken(request);

    if (!token) {
      if (isPublic || isOptional) {
        return true;
      }
      throw new UnauthorizedException('Authentication required');
    }

    try {
      const { payload } = await jwtVerify(token, this.jwks, {
        issuer: this.issuer,
        audience: this.audience,
        algorithms: ['RS256'],
        // Bounded skew so a pod whose clock is a second fast does not reject
        // tokens another pod just issued.
        clockTolerance: 30,
      });

      const principal = toPrincipal(payload);
      request.principal = principal;
      request.userId = principal.userId;

      // Set the headers downstream services read. These are now ours, not the
      // client's.
      request.headers['x-user-id'] = principal.userId;
      request.headers['x-user-roles'] = principal.role;

      return true;
    } catch (error) {
      if (isPublic || isOptional) {
        // A bad token on an optional route degrades to anonymous rather than
        // failing: an expired token should not break the home page.
        this.logger.debug({ msg: 'ignoring invalid token on optional route' });
        return true;
      }
      this.logger.debug({ msg: 'token rejected', reason: (error as Error).message });
      // One message for every failure mode: distinguishing "expired" from
      // "bad signature" is an oracle and is not actionable either way.
      throw new UnauthorizedException('Authentication required');
    }
  }
}

function extractBearerToken(request: Request): string | null {
  const header = request.header('authorization');
  if (header?.startsWith('Bearer ')) {
    return header.slice('Bearer '.length).trim() || null;
  }

  // WebSocket upgrades cannot set headers from the browser, so the token
  // arrives as a query parameter on that one path.
  if (request.path === '/v1/ws' && typeof request.query.token === 'string') {
    return request.query.token;
  }
  return null;
}

function toPrincipal(payload: JWTPayload): Principal {
  if (!payload.sub) {
    throw new UnauthorizedException('Authentication required');
  }
  return {
    userId: payload.sub,
    role: typeof payload.role === 'string' ? payload.role : 'viewer',
    scopes: typeof payload.scope === 'string' ? payload.scope.split(' ').filter(Boolean) : [],
    jti: typeof payload.jti === 'string' ? payload.jti : '',
    handle: typeof payload.handle === 'string' ? payload.handle : undefined,
  };
}
