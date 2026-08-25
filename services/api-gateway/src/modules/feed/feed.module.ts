import { Controller, Delete, Get, Inject, Module, Param, Post, Query, Req } from '@nestjs/common';
import { ApiOperation, ApiTags } from '@nestjs/swagger';
import { IsInt, IsOptional, IsString, Max, Min } from 'class-validator';
import type { Request } from 'express';

import { OptionalAuth, RequireScopes } from '../../common/auth';
import { RateLimit } from '../../common/rate-limit/rate-limit.guard';
import { FEED_UPSTREAM, RECOMMENDATION_UPSTREAM } from '../../upstream/upstream.module';
import type { UpstreamClient } from '../../upstream/upstream.client';

class FeedQueryDto {
  @IsOptional() @IsInt() @Min(1) @Max(100) limit = 20;
  @IsOptional() @IsString() cursor?: string;
  @IsOptional() @IsString() country?: string;
}

/** The subset of recommendation-service's response this controller relays. */
interface RankedFeed {
  items: unknown[];
  degraded?: boolean;
}

@ApiTags('feed')
@Controller()
export class FeedController {
  constructor(
    @Inject(FEED_UPSTREAM) private readonly feed: UpstreamClient,
    @Inject(RECOMMENDATION_UPSTREAM) private readonly recommendation: UpstreamClient,
  ) {}

  /**
   * The home feed.
   *
   * Three sources, in descending order of how personal they are and ascending
   * order of how likely they are to answer:
   *
   *   recommendation-service — ranked against the viewer's history and the
   *   watch quality the warehouse has measured. Given 300ms; past that its
   *   answer would arrive after the page has had to render without it.
   *
   *   feed-service — the viewer's subscriptions in chronological order. Not
   *   personalised, but it is the viewer's own graph and it is cheap.
   *
   *   an empty list with a reason — said out loud rather than served silently,
   *   because a home page that is quietly worse looks like a broken product
   *   with no explanation.
   *
   * A feed is a suggestion. Every step down is better than an error page, and
   * a slow personal feed is worse than a fast impersonal one.
   */
  @Get('feed/home')
  @OptionalAuth()
  @ApiOperation({ summary: 'Personalised home feed' })
  async home(@Query() query: FeedQueryDto, @Req() request: Request) {
    const params = new URLSearchParams({ limit: String(query.limit) });
    if (query.cursor) params.set('cursor', query.cursor);
    if (query.country) params.set('country', query.country);

    // null rather than a thrown error: the breaker's fallback is synchronous,
    // and a sentinel keeps the "try the next source" decision here where the
    // ordering is written down.
    const ranked = await this.recommendation.call<RankedFeed | null>(
      `/v1/recommendations?${params}`,
      { from: request },
      () => null,
    );

    if (ranked && ranked.items.length > 0) {
      return {
        items: ranked.items,
        nextCursor: null,
        // recommendation-service reports when one of its own candidate
        // sources was unavailable. Relayed rather than swallowed, so the
        // client can say "showing popular videos instead".
        degraded: ranked.degraded ?? false,
      };
    }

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
