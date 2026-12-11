import { create } from 'zustand';
import { persist } from 'zustand/middleware';

interface PlayerState {
  /** Current ABR rendition, e.g. "720p". Reported in playback beacons. */
  rendition: string;
  buffering: boolean;

  // Persisted preferences.
  volume: number;
  muted: boolean;
  playbackRate: number;
  autoplayNext: boolean;
  captionsEnabled: boolean;

  setRendition: (rendition: string) => void;
  setBuffering: (buffering: boolean) => void;
  setVolume: (volume: number) => void;
  toggleMuted: () => void;
  setPlaybackRate: (rate: number) => void;
  setAutoplayNext: (enabled: boolean) => void;
  setCaptionsEnabled: (enabled: boolean) => void;
}

/**
 * Player state.
 *
 * Only the viewer's *preferences* are persisted. Transient state — the current
 * rendition, whether we are buffering — deliberately is not: restoring "you
 * were buffering" on the next page load would be meaningless, and restoring a
 * stale rendition would fight ABR on a connection that has since changed.
 */
export const usePlayerStore = create<PlayerState>()(
  persist(
    (set) => ({
      rendition: 'auto',
      buffering: false,
      volume: 1,
      muted: false,
      playbackRate: 1,
      autoplayNext: true,
      captionsEnabled: false,

      setRendition: (rendition) => set({ rendition }),
      setBuffering: (buffering) => set({ buffering }),
      setVolume: (volume) => set({ volume: Math.min(Math.max(volume, 0), 1), muted: volume === 0 }),
      toggleMuted: () => set((state) => ({ muted: !state.muted })),
      setPlaybackRate: (playbackRate) => set({ playbackRate }),
      setAutoplayNext: (autoplayNext) => set({ autoplayNext }),
      setCaptionsEnabled: (captionsEnabled) => set({ captionsEnabled }),
    }),
    {
      name: 'video-platform-player',
      partialize: (state) => ({
        volume: state.volume,
        muted: state.muted,
        playbackRate: state.playbackRate,
        autoplayNext: state.autoplayNext,
        captionsEnabled: state.captionsEnabled,
      }),
    },
  ),
);
