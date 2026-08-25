import {
  Body,
  Controller,
  Delete,
  Get,
  Inject,
  Module,
  Param,
  Patch,
  Post,
  Put,
  Query,
  Req,
} from '@nestjs/common';
import { ApiOperation, ApiTags } from '@nestjs/swagger';
import {
  IsBoolean,
  IsIn,
  IsInt,
  IsOptional,
  IsString,
  Max,
  MaxLength,
  Min,
} from 'class-validator';
import type { Request } from 'express';

import { OptionalAuth, RequireScopes } from '../../common/auth';
import { RateLimit } from '../../common/rate-limit/rate-limit.guard';
import {
  ENGAGEMENT_UPSTREAM,
  VIDEO_UPSTREAM,
} from '../../upstream/upstream.module';
import type { UpstreamClient } from '../../upstream/upstream.client';

class UpdateVideoDto {
  @IsOptional() @IsString() @MaxLength(200) title?: string;
  @IsOptional() @IsString() @MaxLength(5000) description?: string;
  @IsOptional() @IsIn(['public', 'unlisted', 'private', 'scheduled']) visibility?: string;
  @IsOptional() @IsString() @MaxLength(50) category?: string;
  @IsOptional() tags?: string[];
  @IsOptional() ageRestricted?: boolean;
  @IsOptional() @IsString() scheduledAt?: string;
}

class ReactionDto {
  @IsIn(['like', 'dislike', 'none']) type!: string;
}

class ViewBeaconDto {
  @IsString() eventId!: string;
  @IsOptional() @IsString() sessionId?: string;
  @IsOptional() @IsInt() @Min(0) watchMs?: number;
  @IsOptional() @IsInt() @Min(0) positionMs?: number;
  @IsOptional() @IsString() rendition?: string;
  @IsOptional() @IsInt() @Min(0) bufferingMs?: number;
  @IsOptional() @IsInt() @Min(0) startupMs?: number;
  @IsOptional() @IsString() deviceType?: string;
}

class ListQueryDto {
  @IsOptional() @IsInt() @Min(1) @Max(100) limit = 20;
  @IsOptional() @IsString() cursor?: string;
}

class ProgressDto {
  @IsInt() @Min(0) positionMs!: number;
  @IsInt() @Min(0) durationMs!: number;
}

class CreateCommentDto {
  @IsString() @MaxLength(10000) body!: string;
  /** Omitted for a top-level comment. Nesting is capped at one level. */
  @IsOptional() @IsString() parentId?: string;
}

class EditCommentDto {
  @IsString() @MaxLength(10000) body!: string;
}

class HistoryQueryDto {
  @IsOptional() @IsInt() @Min(1) @Max(100) limit = 20;
  @IsOptional() @IsString() cursor?: string;
  /** Restricts to unfinished videos, for the "continue watching" row. */
  @IsOptional() @IsBoolean() incomplete?: boolean;
}

@ApiTags('videos')
@Controller('videos')
export class VideosController {
  constructor(
    @Inject(VIDEO_UPSTREAM) private readonly videos: UpstreamClient,
    @Inject(ENGAGEMENT_UPSTREAM) private readonly engagement: UpstreamClient,
  ) {}

  /**
   * The watch page.
   *
   * Metadata and counters are fetched in parallel — they are independent, and
   * serialising them would add the engagement latency to the video latency for
   * no reason. Counters degrade to nulls if engagement-service is unhealthy;
   * a watch page without a view count still plays video.
   */
  @Get(':videoId')
  @OptionalAuth()
  @ApiOperation({ summary: 'Watch-page payload: metadata plus counters' })
  async getVideo(@Param('videoId') videoId: string, @Req() request: Request) {
    const [video, counters] = await Promise.all([
      this.videos.call<Record<string, unknown>>(`/v1/videos/${videoId}`, { from: request }),
      this.engagement.call<Record<string, unknown> | null>(
        `/v1/videos/${videoId}/counters`,
        { from: request },
        () => null,
      ),
    ]);

    return {
      ...video,
      stats: counters,
      statsStale: counters === null,
    };
  }

  @Get(':videoId/playback')
  @OptionalAuth()
  async getPlayback(@Param('videoId') videoId: string, @Req() request: Request) {
    return this.videos.call(`/v1/videos/${videoId}/playback`, { from: request });
  }

  @Patch(':videoId')
  @RequireScopes('video:write')
  @RateLimit('write')
  async updateVideo(
    @Param('videoId') videoId: string,
    @Body() body: UpdateVideoDto,
    @Req() request: Request,
  ) {
    return this.videos.call(`/v1/videos/${videoId}`, {
      method: 'PATCH',
      body,
      from: request,
    });
  }

  @Delete(':videoId')
  @RequireScopes('video:delete')
  @RateLimit('write')
  async deleteVideo(@Param('videoId') videoId: string, @Req() request: Request) {
    return this.videos.call(`/v1/videos/${videoId}`, { method: 'DELETE', from: request });
  }

  /**
   * A reaction is a PUT because it sets state rather than incrementing it:
   * "this user likes this video" applied twice is the same as applied once.
   * That is what makes it safe to retry without an idempotency key.
   */
  @Put(':videoId/reaction')
  @RequireScopes('video:read')
  @RateLimit('write')
  async setReaction(
    @Param('videoId') videoId: string,
    @Body() body: ReactionDto,
    @Req() request: Request,
  ) {
    return this.engagement.call(`/v1/videos/${videoId}/reaction`, {
      method: 'PUT',
      body: { reaction: body.type },
      from: request,
    });
  }

  /**
   * Playback telemetry. Fire-and-forget by design: a datastore blip must never
   * interrupt playback, so a failure here is swallowed and reported as accepted.
   * The client batches these, so one lost batch is a rounding error.
   */
  @Put(':videoId/view')
  @OptionalAuth()
  async recordView(
    @Param('videoId') videoId: string,
    @Body() body: ViewBeaconDto,
    @Req() request: Request,
  ) {
    return this.engagement.call(
      `/v1/videos/${videoId}/view`,
      { method: 'POST', body, from: request },
      () => ({ accepted: false, buffered: true }),
    );
  }

  /**
   * Watch-position checkpoint, sent every ten seconds during playback.
   *
   * A PUT because it sets the current position rather than appending to a log,
   * which makes a retried checkpoint harmless. Failures are not worth
   * surfacing: the cost of a lost checkpoint is resuming a few seconds early.
   */
  @Put(':videoId/progress')
  @RequireScopes('video:read')
  async saveProgress(
    @Param('videoId') videoId: string,
    @Body() body: ProgressDto,
    @Req() request: Request,
  ) {
    return this.engagement.call(
      `/v1/videos/${videoId}/progress`,
      { method: 'PUT', body, from: request },
      () => ({ videoId, positionMs: body.positionMs, buffered: true }),
    );
  }

  @Get(':videoId/progress')
  @RequireScopes('video:read')
  async getProgress(@Param('videoId') videoId: string, @Req() request: Request) {
    return this.engagement.call(
      `/v1/videos/${videoId}/progress`,
      { from: request },
      // Never watched is position zero, not an error — the watch page asks on
      // every load and must not have to special-case a failure.
      () => ({ videoId, positionMs: 0, durationMs: 0, completed: false }),
    );
  }

  @Get(':videoId/comments')
  @OptionalAuth()
  async listComments(
    @Param('videoId') videoId: string,
    @Query() query: ListQueryDto,
    @Req() request: Request,
  ) {
    const params = new URLSearchParams({ limit: String(query.limit) });
    if (query.cursor) params.set('cursor', query.cursor);

    return this.engagement.call(`/v1/videos/${videoId}/comments?${params}`, { from: request });
  }

  @Post(':videoId/comments')
  @RequireScopes('comment:write')
  @RateLimit('write')
  async createComment(
    @Param('videoId') videoId: string,
    @Body() body: CreateCommentDto,
    @Req() request: Request,
  ) {
    return this.engagement.call(`/v1/videos/${videoId}/comments`, {
      method: 'POST',
      body,
      from: request,
    });
  }

  @Get('/comments/:commentId/replies')
  @OptionalAuth()
  async listReplies(
    @Param('commentId') commentId: string,
    @Query() query: ListQueryDto,
    @Req() request: Request,
  ) {
    const params = new URLSearchParams({ limit: String(query.limit) });
    if (query.cursor) params.set('cursor', query.cursor);

    return this.engagement.call(`/v1/comments/${commentId}/replies?${params}`, { from: request });
  }

  @Patch('/comments/:commentId')
  @RequireScopes('comment:write')
  @RateLimit('write')
  async editComment(
    @Param('commentId') commentId: string,
    @Body() body: EditCommentDto,
    @Req() request: Request,
  ) {
    return this.engagement.call(`/v1/comments/${commentId}`, {
      method: 'PATCH',
      body,
      from: request,
    });
  }

  @Delete('/comments/:commentId')
  @RequireScopes('comment:write')
  @RateLimit('write')
  async deleteComment(@Param('commentId') commentId: string, @Req() request: Request) {
    return this.engagement.call(`/v1/comments/${commentId}`, { method: 'DELETE', from: request });
  }
}

/** Watch history lives under /me, not under a video. */
@ApiTags('me')
@Controller('me')
export class MeController {
  constructor(@Inject(ENGAGEMENT_UPSTREAM) private readonly engagement: UpstreamClient) {}

  @Get('history')
  @RequireScopes('video:read')
  async history(@Query() query: HistoryQueryDto, @Req() request: Request) {
    const params = new URLSearchParams({ limit: String(query.limit) });
    if (query.cursor) params.set('cursor', query.cursor);
    if (query.incomplete) params.set('incomplete', 'true');

    return this.engagement.call(`/v1/me/history?${params}`, { from: request });
  }
}

/**
 * Channel-scoped reads.
 *
 * Unprefixed because the path is /v1/channels/{id}/videos, not
 * /v1/videos/channels/... — VideosController carries a `videos` prefix, so the
 * route cannot live there.
 */
@ApiTags('channels')
@Controller()
export class ChannelsController {
  constructor(@Inject(VIDEO_UPSTREAM) private readonly video: UpstreamClient) {}

  /**
   * A channel's published videos.
   *
   * video-service has implemented this from the beginning and nothing exposed
   * it, so a channel page had no way to list what the channel had published.
   *
   * The `includeUnpublished` flag video-service accepts is deliberately not
   * proxied. An owner's drafts are reachable through the studio endpoints, and
   * forwarding the flag would make whether a draft leaks depend on
   * video-service re-checking the caller correctly — a check better not to
   * depend on than to trust.
   */
  @Get('channels/:channelId/videos')
  @OptionalAuth()
  @ApiOperation({ summary: "List a channel's published videos" })
  async channelVideos(
    @Param('channelId') channelId: string,
    @Query() query: ListQueryDto,
    @Req() request: Request,
  ) {
    const params = new URLSearchParams({ limit: String(query.limit) });
    if (query.cursor) params.set('cursor', query.cursor);

    return this.video.call(`/v1/channels/${channelId}/videos?${params}`, { from: request });
  }
}

@Module({ controllers: [VideosController, MeController, ChannelsController] })
export class VideosModule {}
