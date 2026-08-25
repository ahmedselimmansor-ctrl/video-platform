import { Module } from '@nestjs/common';
import { ConfigModule, ConfigService } from '@nestjs/config';
import { APP_GUARD, APP_INTERCEPTOR } from '@nestjs/core';
import { TerminusModule } from '@nestjs/terminus';
import Redis from 'ioredis';
import { LoggerModule } from 'nestjs-pino';
import { randomUUID } from 'node:crypto';

import { JwtAuthGuard } from './common/auth/jwt-auth.guard';
import { ScopesGuard } from './common/auth/scopes.guard';
import {
  IdempotencyInterceptor,
  REDIS_CLIENT,
} from './common/idempotency/idempotency.interceptor';
import { RateLimitGuard, TOKEN_BUCKET } from './common/rate-limit/rate-limit.guard';
import { TokenBucket } from './common/rate-limit/token-bucket';
import { HealthController } from './health/health.controller';
import { UpstreamModule } from './upstream/upstream.module';
import { AuthModule } from './modules/auth/auth.module';
import { MetricsModule } from './common/metrics/metrics.module';
import { VideosModule } from './modules/videos/videos.module';
import { UploadsModule } from './modules/uploads/uploads.module';
import { FeedModule } from './modules/feed/feed.module';
import { SearchModule } from './modules/search/search.module';

@Module({
  imports: [
    ConfigModule.forRoot({ isGlobal: true, cache: true }),

    LoggerModule.forRoot({
      pinoHttp: {
        // Cloud Logging reads these field names natively, so no log shipper or
        // parsing rules are needed.
        messageKey: 'message',
        customProps: (req) => ({ user_id: (req as { userId?: string }).userId }),
        genReqId: (req, res) => {
          const existing = req.headers['x-request-id'];
          const id = typeof existing === 'string' && existing ? existing : randomUUID();
          res.setHeader('X-Request-Id', id);
          return id;
        },
        redact: {
          // Never log a credential, not even at debug. A log pipeline is a
          // wider blast radius than the request that produced it.
          paths: [
            'req.headers.authorization',
            'req.headers.cookie',
            'req.body.password',
            'res.headers["set-cookie"]',
          ],
          remove: true,
        },
        autoLogging: {
          // Probes fire every few seconds and would drown out real traffic.
          ignore: (req) => req.url === '/healthz' || req.url === '/readyz',
        },
      },
    }),

    TerminusModule,
    MetricsModule,
    UpstreamModule,
    AuthModule,
    VideosModule,
    UploadsModule,
    FeedModule,
    SearchModule,
  ],
  controllers: [HealthController],
  providers: [
    {
      provide: REDIS_CLIENT,
      inject: [ConfigService],
      useFactory: (config: ConfigService) =>
        new Redis(config.get<string>('REDIS_URL', 'redis://localhost:6379'), {
          // Fail fast rather than queueing: Redis backs rate limiting and
          // idempotency, both of which fail open, so a slow retry loop would
          // add latency without adding correctness.
          maxRetriesPerRequest: 2,
          connectTimeout: 1000,
          commandTimeout: 500,
          enableOfflineQueue: false,
          lazyConnect: false,
        }),
    },
    {
      provide: TOKEN_BUCKET,
      inject: [REDIS_CLIENT],
      useFactory: (redis: Redis) => new TokenBucket(redis),
    },

    // Order matters. Auth runs first so the rate limiter can bucket by user
    // rather than by IP, and so identity headers are stripped before anything
    // downstream could read a client-supplied one.
    { provide: APP_GUARD, useClass: JwtAuthGuard },
    { provide: APP_GUARD, useClass: RateLimitGuard },
    { provide: APP_GUARD, useClass: ScopesGuard },

    { provide: APP_INTERCEPTOR, useClass: IdempotencyInterceptor },
  ],
})
export class AppModule {}
