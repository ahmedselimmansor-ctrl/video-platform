import {
  Body,
  Controller,
  Get,
  Inject,
  Module,
  Post,
  Req,
  Res,
  UnauthorizedException,
} from '@nestjs/common';
import { ConfigService } from '@nestjs/config';
import { ApiOperation, ApiTags } from '@nestjs/swagger';
import { IsEmail, IsOptional, IsString, MaxLength, MinLength } from 'class-validator';
import type { Request, Response } from 'express';

import { Public, RequireScopes } from '../../common/auth';
import { RateLimit } from '../../common/rate-limit/rate-limit.guard';
import { CircuitBreaker } from '../../upstream/circuit-breaker';
import { UpstreamClient } from '../../upstream/upstream.client';

export const IDENTITY_UPSTREAM = Symbol('IDENTITY_UPSTREAM');

class RegisterDto {
  @IsString() @MinLength(3) @MaxLength(30) handle!: string;
  @IsEmail() @MaxLength(320) email!: string;
  @IsOptional() @IsString() @MaxLength(100) displayName?: string;
  @IsString() @MinLength(12) @MaxLength(200) password!: string;
}

class LoginDto {
  @IsString() @MaxLength(320) identifier!: string;
  @IsString() @MaxLength(200) password!: string;
}

/**
 * Auth proxy.
 *
 * The gateway forwards to identity-service rather than reimplementing any of
 * it, but it is not a dumb pipe: the refresh cookie has to be relayed in both
 * directions, and the browser must never see the refresh token in a response
 * body.
 */
@ApiTags('auth')
@Controller('auth')
export class AuthController {
  constructor(@Inject(IDENTITY_UPSTREAM) private readonly identity: UpstreamClient) {}

  @Post('register')
  @Public()
  @RateLimit('write')
  @ApiOperation({ summary: 'Create an account' })
  async register(@Body() body: RegisterDto, @Req() request: Request, @Res() response: Response) {
    await this.relay('/v1/auth/register', 'POST', body, request, response);
  }

  @Post('login')
  @Public()
  // Deliberately tighter than the default write limit: this endpoint is the
  // one worth brute-forcing, and Cloud Armor's per-IP rule is too coarse to
  // stop a slow credential-stuffing run on its own.
  @RateLimit('write')
  async login(@Body() body: LoginDto, @Req() request: Request, @Res() response: Response) {
    await this.relay('/v1/auth/login', 'POST', body, request, response);
  }

  /**
   * Rotates the refresh token.
   *
   * Public because an expired access token is exactly when this is called —
   * requiring a valid one would make refresh impossible at the only moment it
   * matters.
   */
  @Post('refresh')
  @Public()
  async refresh(@Req() request: Request, @Res() response: Response) {
    await this.relay('/v1/auth/refresh', 'POST', undefined, request, response);
  }

  @Post('logout')
  @Public()
  async logout(@Req() request: Request, @Res() response: Response) {
    await this.relay('/v1/auth/logout', 'POST', undefined, request, response);
  }

  @Post('logout-everywhere')
  @RequireScopes('video:read')
  async logoutEverywhere(@Req() request: Request, @Res() response: Response) {
    await this.relay('/v1/auth/logout-everywhere', 'POST', undefined, request, response);
  }

  @Get('me')
  @RequireScopes('video:read')
  me(@Req() request: Request) {
    // The principal is already on the request: the guard verified the token
    // locally, so answering this costs no network hop.
    if (!request.principal) {
      throw new UnauthorizedException('Authentication required');
    }
    return {
      userId: request.principal.userId,
      handle: request.principal.handle,
      role: request.principal.role,
      scopes: request.principal.scopes,
    };
  }

  /**
   * Relays a request and, crucially, the Set-Cookie header back.
   *
   * The refresh token lives only in an httpOnly cookie. Dropping the header
   * here would leave the browser with an access token it can never renew, and
   * the user would be signed out fifteen minutes later with no explanation.
   */
  private async relay(
    path: string,
    method: 'POST',
    body: unknown,
    request: Request,
    response: Response,
  ): Promise<void> {
    const upstream = await this.identity.raw(path, {
      method,
      body,
      from: request,
      // The refresh cookie is scoped to the auth path, so it has to be
      // forwarded explicitly rather than relying on identity propagation.
      extraHeaders: request.headers.cookie ? { cookie: request.headers.cookie } : undefined,
    });

    const setCookie = upstream.headers.getSetCookie?.() ?? [];
    if (setCookie.length > 0) {
      response.setHeader('Set-Cookie', setCookie);
    }

    response.status(upstream.status);
    if (upstream.status === 204) {
      response.end();
      return;
    }
    response.json(upstream.body);
  }
}

@Module({
  providers: [
    {
      provide: IDENTITY_UPSTREAM,
      inject: [ConfigService],
      useFactory: (config: ConfigService) =>
        new UpstreamClient({
          name: 'identity',
          baseUrl: config.get<string>('IDENTITY_SERVICE_URL', 'http://localhost:8081'),
          // Wider than the 100ms token-validation budget: registration and
          // login run bcrypt at cost 12, which is ~250ms by design.
          timeoutMs: 2000,
          breaker: new CircuitBreaker({ name: 'identity' }),
        }),
    },
  ],
  controllers: [AuthController],
  exports: [IDENTITY_UPSTREAM],
})
export class AuthModule {}
