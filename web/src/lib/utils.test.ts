import { describe, expect, it } from 'vitest';

import { formatBytes, formatCount, formatDuration } from './utils';

describe('formatCount', () => {
  it('shows exact numbers below a thousand', () => {
    expect(formatCount(0)).toBe('0');
    expect(formatCount(999)).toBe('999');
  });

  it('abbreviates larger counts', () => {
    expect(formatCount(1000)).toBe('1K');
    expect(formatCount(1500)).toBe('1.5K');
    expect(formatCount(15_000)).toBe('15K');
    expect(formatCount(1_200_000)).toBe('1.2M');
    expect(formatCount(2_500_000_000)).toBe('2.5B');
  });

  it('drops a trailing .0', () => {
    // "1.0M views" reads as a rounding artefact rather than a number.
    expect(formatCount(1_000_000)).toBe('1M');
  });
});

describe('formatDuration', () => {
  it('formats under an hour as M:SS', () => {
    expect(formatDuration(0)).toBe('0:00');
    expect(formatDuration(5_000)).toBe('0:05');
    expect(formatDuration(65_000)).toBe('1:05');
    expect(formatDuration(600_000)).toBe('10:00');
  });

  it('formats over an hour as H:MM:SS', () => {
    expect(formatDuration(3_600_000)).toBe('1:00:00');
    expect(formatDuration(3_725_000)).toBe('1:02:05');
  });

  it('handles a video that is still transcoding', () => {
    // durationMs is null until the transcode finishes, and the card still has
    // to render.
    expect(formatDuration(Number.NaN)).toBe('0:00');
    expect(formatDuration(-1)).toBe('0:00');
  });
});

describe('formatBytes', () => {
  it('scales to the right unit', () => {
    expect(formatBytes(512)).toBe('512 B');
    expect(formatBytes(2048)).toBe('2.0 KB');
    expect(formatBytes(5 * 1024 * 1024)).toBe('5.0 MB');
    expect(formatBytes(3 * 1024 ** 3)).toBe('3.0 GB');
  });
});
