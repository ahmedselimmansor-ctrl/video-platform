'use client';

import { useCallback, useRef, useState } from 'react';

import { ApiError } from '@/lib/api/client';
import {
  startUpload,
  type UploadHandle,
  type UploadProgress,
} from '@/lib/upload/resumable-upload';
import { formatBytes } from '@/lib/utils';

const ACCEPTED = 'video/mp4,video/quicktime,video/x-matroska,video/webm';

export default function UploadPage() {
  const [file, setFile] = useState<File | null>(null);
  const [title, setTitle] = useState('');
  const [progress, setProgress] = useState<UploadProgress | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [paused, setPaused] = useState(false);
  const [videoId, setVideoId] = useState<string | null>(null);

  const handleRef = useRef<UploadHandle | null>(null);

  const begin = useCallback(async () => {
    if (!file) return;
    setError(null);

    try {
      const handle = await startUpload({
        file,
        title: title || file.name,
        visibility: 'private',
        onProgress: setProgress,
        onError: (err) => setError(err.message),
      });

      handleRef.current = handle;
      setVideoId(handle.videoId);
      await handle.done;
    } catch (err) {
      // The API's problem+json carries a stable `type`, so quota exhaustion can
      // be explained specifically rather than as a generic failure.
      if (err instanceof ApiError) {
        setError(
          err.reason === 'quota-exceeded'
            ? 'You have reached your upload limit for now. Try again later.'
            : (err.problem.detail ?? err.problem.title),
        );
      } else {
        setError((err as Error).message);
      }
    }
  }, [file, title]);

  const togglePause = useCallback(() => {
    const handle = handleRef.current;
    if (!handle) return;

    if (paused) {
      handle.resume();
    } else {
      handle.pause();
    }
    setPaused(!paused);
  }, [paused]);

  const cancel = useCallback(async () => {
    await handleRef.current?.abort();
    handleRef.current = null;
    setProgress(null);
    setVideoId(null);
    setFile(null);
  }, []);

  const uploading = progress !== null && progress.percent < 100;
  const complete = progress?.percent === 100;

  return (
    <div className="mx-auto w-full max-w-2xl px-4 py-10">
      <h1 className="mb-6 text-2xl font-semibold">Upload a video</h1>

      {!file && (
        <label className="flex cursor-pointer flex-col items-center gap-3 rounded-xl border-2 border-dashed border-border p-16 text-center hover:bg-muted/50">
          <span className="text-sm font-medium">Choose a video file</span>
          <span className="text-xs text-muted-foreground">
            MP4, MOV, MKV, or WebM · up to 16 GB
          </span>
          <input
            type="file"
            accept={ACCEPTED}
            className="sr-only"
            onChange={(event) => {
              const selected = event.target.files?.[0];
              if (selected) {
                setFile(selected);
                setTitle(selected.name.replace(/\.[^.]+$/, ''));
              }
            }}
          />
        </label>
      )}

      {file && (
        <div className="flex flex-col gap-5">
          <div className="rounded-lg border border-border p-4">
            <p className="text-sm font-medium">{file.name}</p>
            <p className="text-xs text-muted-foreground">{formatBytes(file.size)}</p>
          </div>

          <label className="flex flex-col gap-2">
            <span className="text-sm font-medium">Title</span>
            <input
              value={title}
              onChange={(event) => setTitle(event.target.value)}
              maxLength={200}
              className="rounded-md border border-input bg-background px-3 py-2 text-sm"
              disabled={uploading}
            />
          </label>

          {progress && (
            <div className="flex flex-col gap-2">
              <div
                className="h-2 w-full overflow-hidden rounded-full bg-muted"
                role="progressbar"
                aria-valuenow={progress.percent}
                aria-valuemin={0}
                aria-valuemax={100}
                aria-label="Upload progress"
              >
                <div
                  className="h-full bg-primary transition-[width] duration-300"
                  style={{ width: `${progress.percent}%` }}
                />
              </div>

              <p className="text-xs text-muted-foreground">
                {formatBytes(progress.uploadedBytes)} of {formatBytes(progress.totalBytes)}
                {/* Only shown once the rate estimate has settled — an ETA that
                    swings between 10 seconds and 10 minutes is worse than none. */}
                {progress.secondsRemaining !== null && (
                  <> · about {formatEta(progress.secondsRemaining)} remaining</>
                )}
              </p>
            </div>
          )}

          {error && (
            <p role="alert" className="rounded-md bg-destructive/10 px-3 py-2 text-sm text-destructive">
              {error}
            </p>
          )}

          {complete && videoId && (
            <p role="status" className="rounded-md bg-muted px-3 py-2 text-sm">
              Upload complete. Your video is being processed and will appear on your channel when
              it is ready.
            </p>
          )}

          <div className="flex gap-3">
            {!progress && (
              <button
                type="button"
                onClick={begin}
                className="rounded-md bg-primary px-4 py-2 text-sm font-medium text-primary-foreground"
              >
                Start upload
              </button>
            )}

            {uploading && (
              <button
                type="button"
                onClick={togglePause}
                className="rounded-md bg-secondary px-4 py-2 text-sm font-medium text-secondary-foreground"
              >
                {paused ? 'Resume' : 'Pause'}
              </button>
            )}

            {progress && !complete && (
              <button
                type="button"
                onClick={cancel}
                className="rounded-md px-4 py-2 text-sm font-medium text-destructive"
              >
                Cancel
              </button>
            )}
          </div>
        </div>
      )}
    </div>
  );
}

function formatEta(seconds: number): string {
  if (seconds < 60) return `${seconds} seconds`;
  const minutes = Math.round(seconds / 60);
  if (minutes < 60) return `${minutes} minute${minutes === 1 ? '' : 's'}`;
  const hours = Math.round(minutes / 60);
  return `${hours} hour${hours === 1 ? '' : 's'}`;
}
