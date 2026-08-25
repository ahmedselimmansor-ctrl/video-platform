import { Controller, Get, Inject, Module, Query, Req } from '@nestjs/common';
import { ApiOperation, ApiTags } from '@nestjs/swagger';
import { IsInt, IsOptional, IsString, Length, Max, Min } from 'class-validator';
import type { Request } from 'express';

import { OptionalAuth } from '../../common/auth';
import { RateLimit } from '../../common/rate-limit/rate-limit.guard';
import { SEARCH_UPSTREAM } from '../../upstream/upstream.module';
import type { UpstreamClient } from '../../upstream/upstream.client';

class SearchQueryDto {
  // Bounds match search-service, so a query it would reject is rejected here
  // rather than spending an upstream call to be told so.
  @IsString() @Length(1, 200) q!: string;

  @IsOptional() @IsInt() @Min(1) @Max(50) limit = 20;

  // Deep paging is capped rather than unbounded: nobody reaches page 50 of a
  // search, and an uncapped offset is a cheap way to make Postgres sort the
  // whole result set on every request.
  @IsOptional() @IsInt() @Min(0) @Max(1000) offset = 0;
}

@ApiTags('search')
@Controller()
export class SearchController {
  constructor(@Inject(SEARCH_UPSTREAM) private readonly search: UpstreamClient) {}

  /**
   * Full-text search over public, ready videos.
   *
   * Anonymous by design — search is how people arrive, and requiring a login to
   * find anything would make the platform invisible to everyone who has not
   * signed up yet. The rate limit is per-IP for those callers.
   */
  @Get('search')
  @OptionalAuth()
  @RateLimit('search')
  @ApiOperation({ summary: 'Search videos' })
  async search_(@Query() query: SearchQueryDto, @Req() request: Request) {
    const params = new URLSearchParams({
      q: query.q,
      limit: String(query.limit),
      offset: String(query.offset),
    });

    // Degrades rather than fails. A search box that returns nothing with an
    // explanation is a far better outcome than an error page, and search is
    // not on the critical path of watching anything.
    return this.search.call<unknown>(`/v1/search?${params}`, { from: request }, () => ({
      query: query.q,
      items: [],
      degraded: true,
      reason: 'Search is temporarily unavailable.',
    }));
  }
}

@Module({ controllers: [SearchController] })
export class SearchModule {}
