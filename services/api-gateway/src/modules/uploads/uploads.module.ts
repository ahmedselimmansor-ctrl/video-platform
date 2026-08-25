import {
  Body,
  Controller,
  Delete,
  Get,
  Headers,
  Inject,
  Module,
  Param,
  Post,
  Req,
} from '@nestjs/common';
import { ApiOperation, ApiTags } from '@nestjs/swagger';
import { IsIn, IsInt, IsOptional, IsString, Max, MaxLength, Min } from 'class-validator';
import type { Request } from 'express';

import { RequireScopes } from '../../common/auth';
import { RateLimit } from '../../common/rate-limit/rate-limit.guard';
import { UPLOAD_UPSTREAM } from '../../upstream/upstream.module';
import type { UpstreamClient } from '../../upstream/upstream.client';

class CreateUploadDto {
  @IsString() @MaxLength(255) filename!: string;

  /**
   * Validated again by upload-service against its allowlist, and a third time
   * by transcode-service with ffprobe. A Content-Type is a client claim, not a
   * fact about the bytes.
   */
  @IsIn(['video/mp4', 'video/quicktime', 'video/x-matroska', 'video/webm', 'video/x-msvideo'])
  contentType!: string;

  @IsInt() @Min(1024) @Max(16 * 1024 * 1024 * 1024) sizeBytes!: number;

  @IsOptional() @IsString() @MaxLength(200) title?: string;
  @IsOptional() @IsString() @MaxLength(5000) description?: string;
  @IsOptional() @IsIn(['public', 'unlisted', 'private', 'scheduled']) visibility?: string;
}

@ApiTags('uploads')
@Controller('uploads')
export class UploadsController {
  constructor(@Inject(UPLOAD_UPSTREAM) private readonly uploads: UpstreamClient) {}

  /**
   * Creates a resumable upload session.
   *
   * The response carries a signed GCS session URI that the client PUTs chunks
   * to directly — video bytes never traverse this gateway or any of our pods.
   */
  @Post()
  @RequireScopes('video:write')
  @RateLimit('upload')
  @ApiOperation({ summary: 'Create a resumable upload session' })
  async create(
    @Body() body: CreateUploadDto,
    @Headers('idempotency-key') idempotencyKey: string,
    @Req() request: Request,
  ) {
    return this.uploads.call('/v1/uploads', {
      method: 'POST',
      body,
      from: request,
      extraHeaders: idempotencyKey ? { 'idempotency-key': idempotencyKey } : undefined,
    });
  }

  /** Returns the committed byte offset so an interrupted client can resume. */
  @Get(':sessionId')
  @RequireScopes('video:write')
  async get(@Param('sessionId') sessionId: string, @Req() request: Request) {
    return this.uploads.call(`/v1/uploads/${sessionId}`, { from: request });
  }

  /**
   * A client-side hint that the PUT finished. The authoritative trigger is the
   * GCS object.finalize event, so this only shortens perceived latency — if the
   * client never calls it, the pipeline still runs.
   */
  @Post(':sessionId/complete')
  @RequireScopes('video:write')
  async complete(@Param('sessionId') sessionId: string, @Req() request: Request) {
    return this.uploads.call(`/v1/uploads/${sessionId}/complete`, {
      method: 'POST',
      from: request,
    });
  }

  @Delete(':sessionId')
  @RequireScopes('video:write')
  async abort(@Param('sessionId') sessionId: string, @Req() request: Request) {
    return this.uploads.call(`/v1/uploads/${sessionId}`, { method: 'DELETE', from: request });
  }
}

@Module({ controllers: [UploadsController] })
export class UploadsModule {}
