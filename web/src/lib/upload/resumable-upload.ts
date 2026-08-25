/**
 * Resumable direct-to-GCS upload.
 *
 * The bytes go straight from the browser to Cloud Storage using a signed
 * session URI — they never pass through our API. That means upload throughput
 * is GCS's problem rather than something our autoscaler has to absorb, and a
 * 4 GB upload over a flaky connection resumes from the last committed byte
 * instead of restarting.
 */

import { apiFetch, newIdempotencyKey } from '@/lib/api/client';

export interface UploadSession {
  session_id: string;
  video_id: string;
  upload_url: string;
  chunk_size: number;
  expires_at: string;
}

export interface UploadProgress {
  uploadedBytes: number;
  totalBytes: number;
  percent: number;
  /** Rolling estimate; null until enough samples exist to be meaningful. */
  bytesPerSecond: number | null;
  secondsRemaining: number | null;
}

export interface UploadHandle {
  readonly videoId: string;
  readonly sessionId: string;
  /** Resolves when every byte is committed. */
  readonly done: Promise<void>;
  pause: () => void;
  resume: () => void;
  abort: () => Promise<void>;
}

export interface UploadOptions {
  file: File;
  title?: string;
  description?: string;
  visibility?: 'public' | 'unlisted' | 'private';
  onProgress?: (progress: UploadProgress) => void;
  onError?: (error: Error) => void;
}

const MAX_CHUNK_RETRIES = 5;

export async function startUpload(options: UploadOptions): Promise<UploadHandle> {
  const { file } = options;

  // The idempotency key is generated once and reused on retry, so a flaky
  // network cannot turn one upload into several orphaned staging objects.
  const session = await apiFetch<UploadSession>('/v1/uploads', {
    method: 'POST',
    idempotencyKey: newIdempotencyKey(),
    body: {
      filename: file.name,
      contentType: file.type,
      sizeBytes: file.size,
      title: options.title ?? file.name,
      description: options.description,
      visibility: options.visibility ?? 'private',
    },
  });

  let paused = false;
  let aborted = false;
  let resumeSignal: (() => void) | null = null;

  const done = uploadChunks({
    file,
    session,
    onProgress: options.onProgress,
    isPaused: () => paused,
    isAborted: () => aborted,
    waitForResume: () => new Promise<void>((resolve) => (resumeSignal = resolve)),
  }).catch((error: Error) => {
    options.onError?.(error);
    throw error;
  });

  return {
    videoId: session.video_id,
    sessionId: session.session_id,
    done,
    pause: () => {
      paused = true;
    },
    resume: () => {
      paused = false;
      resumeSignal?.();
      resumeSignal = null;
    },
    abort: async () => {
      aborted = true;
      resumeSignal?.();
      // Tell the server so the staging object is deleted now rather than
      // waiting for the lifecycle rule.
      await apiFetch(`/v1/uploads/${session.session_id}`, { method: 'DELETE' }).catch(
        () => undefined,
      );
    },
  };
}

interface ChunkLoopArgs {
  file: File;
  session: UploadSession;
  onProgress?: (progress: UploadProgress) => void;
  isPaused: () => boolean;
  isAborted: () => boolean;
  waitForResume: () => Promise<void>;
}

async function uploadChunks(args: ChunkLoopArgs): Promise<void> {
  const { file, session, onProgress, isPaused, isAborted, waitForResume } = args;
  const chunkSize = session.chunk_size;

  // Ask GCS what it already has. On a fresh upload this is zero; after an
  // interruption it is exactly where to continue from.
  let offset = await queryCommittedOffset(session.upload_url, file.size);

  const startedAt = performance.now();
  const startOffset = offset;

  while (offset < file.size) {
    if (isAborted()) {
      throw new Error('Upload aborted');
    }
    if (isPaused()) {
      await waitForResume();
      continue;
    }

    const end = Math.min(offset + chunkSize, file.size);
    const chunk = file.slice(offset, end);

    const committed = await putChunkWithRetry(session.upload_url, chunk, offset, end, file.size);
    offset = committed;

    if (onProgress) {
      const elapsedSeconds = (performance.now() - startedAt) / 1000;
      const transferred = offset - startOffset;
      // Only report a rate once there is enough of a sample for it not to be
      // wildly wrong — an ETA that swings between 10 seconds and 10 minutes is
      // worse than no ETA.
      const rate = elapsedSeconds > 2 ? transferred / elapsedSeconds : null;

      onProgress({
        uploadedBytes: offset,
        totalBytes: file.size,
        percent: Math.round((offset / file.size) * 100),
        bytesPerSecond: rate,
        secondsRemaining: rate ? Math.round((file.size - offset) / rate) : null,
      });
    }
  }

  // A hint that shortens perceived latency. The authoritative trigger is the
  // GCS finalize event, so a failure here does not stall the pipeline.
  await apiFetch(`/v1/uploads/${session.session_id}/complete`, { method: 'POST' }).catch(
    () => undefined,
  );
}

/**
 * Queries the resumable session: an empty PUT with `Content-Range: bytes` and a
 * wildcard. GCS answers 308 with a Range header describing what it holds.
 */
async function queryCommittedOffset(sessionUri: string, totalBytes: number): Promise<number> {
  const response = await fetch(sessionUri, {
    method: 'PUT',
    headers: { 'Content-Range': `bytes */${totalBytes}` },
  });

  if (response.status === 200 || response.status === 201) {
    return totalBytes; // already complete
  }
  if (response.status === 308) {
    const range = response.headers.get('Range');
    if (!range) {
      return 0;
    }
    // "bytes=0-524287" — the end offset is inclusive.
    const end = Number(range.split('-')[1]);
    return Number.isFinite(end) ? end + 1 : 0;
  }
  if (response.status === 404 || response.status === 410) {
    throw new Error('This upload session has expired. Please start again.');
  }
  return 0;
}

/**
 * Uploads one chunk, retrying with exponential backoff and full jitter.
 *
 * Jitter matters even for a single client: several tabs or several files
 * uploading at once would otherwise retry in lockstep against the same
 * momentarily-degraded connection.
 */
async function putChunkWithRetry(
  sessionUri: string,
  chunk: Blob,
  start: number,
  end: number,
  totalBytes: number,
): Promise<number> {
  let lastError: Error | null = null;

  for (let attempt = 0; attempt < MAX_CHUNK_RETRIES; attempt++) {
    if (attempt > 0) {
      const backoff = Math.min(30_000, 500 * 2 ** attempt) * (0.5 + Math.random() * 0.5);
      await new Promise((resolve) => setTimeout(resolve, backoff));

      // Re-query rather than assuming: the failed attempt may in fact have
      // committed, and re-sending would corrupt the object.
      const committed = await queryCommittedOffset(sessionUri, totalBytes);
      if (committed >= end) {
        return committed;
      }
    }

    try {
      const response = await fetch(sessionUri, {
        method: 'PUT',
        headers: { 'Content-Range': `bytes ${start}-${end - 1}/${totalBytes}` },
        body: chunk,
      });

      if (response.status === 200 || response.status === 201) {
        return totalBytes;
      }
      if (response.status === 308) {
        const range = response.headers.get('Range');
        const committedEnd = range ? Number(range.split('-')[1]) : end - 1;
        return Number.isFinite(committedEnd) ? committedEnd + 1 : end;
      }
      if (response.status === 400 || response.status === 403 || response.status === 404) {
        // A permanent rejection — a retry cannot change the answer.
        throw new Error(`Upload rejected by storage (HTTP ${response.status}).`);
      }
      lastError = new Error(`Chunk upload failed with HTTP ${response.status}`);
    } catch (error) {
      // A thrown permanent error must not be swallowed by the retry loop.
      if (error instanceof Error && error.message.startsWith('Upload rejected')) {
        throw error;
      }
      lastError = error as Error;
    }
  }

  throw lastError ?? new Error('Chunk upload failed');
}
