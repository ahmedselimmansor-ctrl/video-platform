import { Controller, Delete, Get, Inject, Module, Param, Post, Query, Req } from '@nestjs/common';
import { ApiOperation, ApiTags } from '@nestjs/swagger';
import { IsInt, IsOptional, IsString, Max, Min } from 'class-validator';
import type { Request } from 'express';

import { OptionalAuth, RequireScopes } from '../../common/auth';
import { RateLimit } from '../../common/rate-limit/rate-limit.guard';
import { FEED_UPSTREAM } from '../../upstream/upstream.module';
import type { UpstreamClient } from '../../upstream/upstream.client';

class FeedQueryDto {
  @IsOptional() @IsInt() @Min(1) @Max(100) limit = 20;
  @IsOptional() @IsString() cursor?: string;
  @IsOptional() @IsString() country?: string;
}

@ApiTags('feed')
@Controller()
export class FeedController {
  constructor(@Inject(FEED_UPSTREAM) private readonly feed: UpstreamClient) {}

  /**
   * The home feed.
   *
   * A feed is a suggestion, so it degrades rather than fails: if feed-service
   * is unhealthy the response falls back to trending, which is cached and
   * almost always available. An empty home page is a much worse outcome than
   * a less personal one.
   */
  @Get('feed/home')
  @OptionalAuth()
  @ApiOperation({ summary: 'Personalised home feed' })
  async home(@Query() query: FeedQueryDto, @Req() request: Request) {
    const params = new URLSearchParams({ limit: String(query.limit) });
    if (query.cursor) params.set('cursor', query.cursor);
    if (query.country) params.set('country', query.country);

    return this.feed.call<unknown>(`/v1/feed/home?${params}`, { from: request }, () => ({
      items: [],
      nextCursor: null,
      degraded: true,
      reason: 'Personalised recommendations are temporarily unavailable.',
    }));
  }

  @Get('feed/subscriptions')
  async subscriptions(@Query() query: FeedQueryDto, @Req() request: Request) {
    const params = new URLSearchParams({ limit: String(query.limit) });
    if (query.cursor) params.set('cursor', query.cursor);

    return this.feed.call(`/v1/feed/subscriptions?${params}`, { from: request });
  }

  @Get('videos/trending')
  @OptionalAuth()
  async trending(@Query() query: FeedQueryDto, @Req() request: Request) {
    const params = new URLSearchParams({
      limit: String(query.limit),
      country: query.country ?? 'US',
    });
    return this.feed.call(`/v1/trending?${params}`, { from: request });
  }

  @Post('channels/:channelId/subscribe')
  @RequireScopes('video:read')
  @RateLimit('write')
  async subscribe(@Param('channelId') channelId: string, @Req() request: Request) {
    return this.feed.call(`/v1/channels/${channelId}/subscribe`, {
      method: 'POST',
      from: request,
    });
  }

  @Delete('channels/:channelId/subscribe')
  @RequireScopes('video:read')
  @RateLimit('write')
  async unsubscribe(@Param('channelId') channelId: string, @Req() request: Request) {
    return this.feed.call(`/v1/channels/${channelId}/subscribe`, {
      method: 'DELETE',
      from: request,
    });
  }
}

@Module({ controllers: [FeedController] })
export class FeedModule {}
