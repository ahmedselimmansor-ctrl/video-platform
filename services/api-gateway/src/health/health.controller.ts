import { Controller, Get, Inject } from '@nestjs/common';
import { ApiExcludeController } from '@nestjs/swagger';
import type Redis from 'ioredis';

import { Public } from '../common/auth';
import { REDIS_CLIENT } from '../common/idempotency/idempotency.interceptor';
import { SkipRateLimit } from '../common/rate-limit/rate-limit.guard';
import {
  ENGAGEMENT_UPSTREAM,
  FEED_UPSTREAM,
  UPLOAD_UPSTREAM,
  VIDEO_UPSTREAM,
} from '../upstream/upstream.module';
import type { UpstreamClient } from '../upstream/upstream.client';

@ApiExcludeController()
@Controller()
export class HealthController {
  constructor(
    @Inject(REDIS_CLIENT) private readonly redis: Redis,
    @Inject(VIDEO_UPSTREAM) private readonly video: UpstreamClient,
    @Inject(UPLOAD_UPSTREAM) private readonly upload: UpstreamClient,
    @Inject(ENGAGEMENT_UPSTREAM) private readonly engagement: UpstreamClient,
    @Inject(FEED_UPSTREAM) private readonly feed: UpstreamClient,
  ) {}

  /**
   * Liveness answers "is this process wedged", nothing more.
   *
   * It deliberately checks no dependencies: a readiness-style check here would
   * make a Redis blip restart every gateway pod simultaneously, turning a
   * degraded minute into an outage.
   */
  @Get('healthz')
  @Public()
  @SkipRateLimit()
  live() {
    return { status: 'ok' };
  }

  /**
   * Readiness answers "should traffic come here".
   *
   * Redis is checked because rate limiting and idempotency depend on it — but
   * both fail open, so a Redis outage is reported as degraded rather than
   * unready. Pulling every gateway pod out of rotation over a cache blip would
   * be self-inflicted downtime.
   */
  @Get('readyz')
  @Public()
  @SkipRateLimit()
  async ready() {
    const redisOk = await this.redis
      .ping()
      .then(() => true)
      .catch(() => false);

    return {
      status: 'ready',
      checks: {
        redis: redisOk ? 'ok' : 'degraded (limits and idempotency fail open)',
      },
      upstreams: {
        video: this.video.breakerState(),
        upload: this.upload.breakerState(),
        engagement: this.engagement.breakerState(),
        feed: this.feed.breakerState(),
      },
    };
  }
}
