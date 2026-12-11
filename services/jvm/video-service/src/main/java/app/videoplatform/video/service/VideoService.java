package app.videoplatform.video.service;

import app.videoplatform.common.ConsistencyToken;
import app.videoplatform.video.domain.Video;
import app.videoplatform.video.domain.VideoStatus;
import app.videoplatform.video.domain.Visibility;
import app.videoplatform.video.repo.VideoRepository;
import java.time.Duration;
import java.time.Instant;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.UUID;
import java.util.function.Function;
import java.util.stream.Collectors;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.data.domain.Limit;
import org.springframework.data.redis.core.StringRedisTemplate;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

/** Video catalogue reads and writes. */
@Service
public class VideoService {

    private static final Logger log = LoggerFactory.getLogger(VideoService.class);

    /**
     * Short by design. Cache invalidation is write-through in the same code
     * path that commits, so this TTL is the bound on how wrong we can be when
     * an invalidation fails — not the primary freshness mechanism.
     */
    private static final Duration METADATA_TTL = Duration.ofMinutes(5);
    private static final String CACHE_PREFIX = "video:meta:";
    private static final int MAX_BATCH = 100;

    private final VideoRepository videos;
    private final StringRedisTemplate redis;

    public VideoService(VideoRepository videos, StringRedisTemplate redis) {
        this.videos = videos;
        this.redis = redis;
    }

    public static class VideoNotFoundException extends RuntimeException {
        @java.io.Serial
        private static final long serialVersionUID = 1L;

        public VideoNotFoundException(UUID id) {
            super("video " + id + " not found");
        }
    }

    public static class NotOwnerException extends RuntimeException {
        @java.io.Serial
        private static final long serialVersionUID = 1L;

        public NotOwnerException() {
            super("not permitted to modify this video");
        }
    }

    public record Page<T>(List<T> items, String nextCursor) {
    }

    /**
     * Reads a video, honouring a read-your-writes token when the caller supplies
     * one.
     *
     * <p>Without a token this is a cached read: a viewer seeing a title that is
     * five minutes stale is a non-event. With a token — which only the author
     * has, immediately after editing — the cache is bypassed so they see their
     * own change. One user pays; a million viewers do not.
     */
    @Transactional(readOnly = true)
    public Video get(UUID videoId, ConsistencyToken token) {
        if (token == null) {
            Optional<Video> cached = readCached(videoId);
            if (cached.isPresent()) {
                return cached.get();
            }
        }
        Video video = videos.findActiveById(videoId).orElseThrow(() -> new VideoNotFoundException(videoId));
        cache(video);
        return video;
    }

    @Transactional(readOnly = true)
    public Map<UUID, Video> batchGet(List<UUID> videoIds) {
        if (videoIds.isEmpty()) {
            return Map.of();
        }
        if (videoIds.size() > MAX_BATCH) {
            // Refuse rather than truncate: a caller that asked for 500 and got
            // 100 would render a page with silent holes in it.
            throw new IllegalArgumentException(
                    "batch size " + videoIds.size() + " exceeds the limit of " + MAX_BATCH);
        }
        return videos.findActiveByIds(videoIds).stream()
                .collect(Collectors.toMap(Video::getVideoId, Function.identity(),
                        (a, b) -> a, LinkedHashMap::new));
    }

    @Transactional(readOnly = true)
    public Page<Video> listChannelVideos(UUID ownerId, int limit, String cursor, boolean includeUnpublished) {
        int size = clampLimit(limit);
        Cursor decoded = Cursor.decode(cursor);

        // Fetch one extra to learn whether another page exists, without a
        // second count query.
        List<Video> found = includeUnpublished
                ? videos.findAllByOwner(ownerId, decoded.timestamp(), decoded.videoId(), Limit.of(size + 1))
                : videos.findPublishedByOwner(ownerId, decoded.timestamp(), decoded.videoId(), Limit.of(size + 1));

        if (found.size() <= size) {
            return new Page<>(found, null);
        }
        List<Video> page = found.subList(0, size);
        Video last = page.get(page.size() - 1);
        Instant cursorAt = includeUnpublished ? last.getCreatedAt() : last.getPublishedAt();
        return new Page<>(page, new Cursor(cursorAt, last.getVideoId()).encode());
    }

    @Transactional
    public Video create(UUID videoId, UUID ownerId, String title, Visibility visibility) {
        Video video = videos.save(Video.create(videoId, ownerId, title, visibility));
        log.info("created video {} for owner {}", videoId, ownerId);
        return video;
    }

    @Transactional
    public Video updateMetadata(UUID videoId, UUID actorId, String title, String description,
                                Visibility visibility, String category, List<String> tags,
                                Boolean ageRestricted, Instant scheduledAt) {
        Video video = videos.findActiveById(videoId).orElseThrow(() -> new VideoNotFoundException(videoId));
        // Authorization is re-checked here, not only at the gateway. A
        // compromised gateway or an internal caller that skips it must not
        // become a full authorization bypass.
        if (!video.getOwnerId().equals(actorId)) {
            throw new NotOwnerException();
        }

        video.applyMetadata(title, description, visibility, category, tags, ageRestricted, scheduledAt);
        videos.save(video);
        invalidate(videoId);
        return video;
    }

    /**
     * Applies a transcode lifecycle update.
     *
     * <p>Called from an at-least-once Pub/Sub consumer, so it must be safe to
     * apply twice. The entity's own guards make a repeated terminal transition
     * a no-op; returning false lets the caller ack without republishing.
     */
    @Transactional
    public boolean applyStatus(UUID videoId, VideoStatus status, String hls, String dash,
                               List<String> renditions, String thumbnailUrl,
                               Long durationMs, long ladderVersion, String failureReason) {
        Video video = videos.findActiveById(videoId).orElseThrow(() -> new VideoNotFoundException(videoId));

        boolean changed = switch (status) {
            case READY -> video.markReady(hls, dash, renditions, thumbnailUrl, durationMs, ladderVersion);
            case FAILED -> video.markFailed(failureReason);
            case PROCESSING -> {
                video.markProcessing();
                yield true;
            }
            default -> false;
        };

        if (changed) {
            videos.save(video);
            invalidate(videoId);
            log.info("video {} is now {}", videoId, status);
        }
        return changed;
    }

    @Transactional
    public void delete(UUID videoId, UUID actorId) {
        Video video = videos.findActiveById(videoId).orElseThrow(() -> new VideoNotFoundException(videoId));
        if (!video.getOwnerId().equals(actorId)) {
            throw new NotOwnerException();
        }
        // Soft delete: the media objects are removed by a lifecycle job once
        // the retention window passes, so an accidental delete is recoverable.
        video.softDelete();
        videos.save(video);
        invalidate(videoId);
    }

    /** Publishes scheduled videos whose time has come. */
    @Transactional
    public int publishDue() {
        List<Video> due = videos.findDueForPublication(Instant.now(), Limit.of(100));
        for (Video video : due) {
            video.applyMetadata(null, null, Visibility.PUBLIC, null, null, null, null);
            videos.save(video);
            invalidate(video.getVideoId());
        }
        return due.size();
    }

    // ---- caching ----

    private Optional<Video> readCached(UUID videoId) {
        try {
            // The cache holds the entity identifier only; the hydrated read is
            // still one indexed primary-key lookup. Caching the serialised
            // entity would make every schema change a cache-poisoning event.
            String marker = redis.opsForValue().get(CACHE_PREFIX + videoId);
            if (marker == null) {
                return Optional.empty();
            }
            return videos.findActiveById(videoId);
        } catch (RuntimeException e) {
            // A cache outage must degrade to slower, never to broken.
            log.warn("cache read failed for video {}: {}", videoId, e.getMessage());
            return Optional.empty();
        }
    }

    private void cache(Video video) {
        try {
            redis.opsForValue().set(CACHE_PREFIX + video.getVideoId(),
                    String.valueOf(video.getUpdatedAt().toEpochMilli()), METADATA_TTL);
        } catch (RuntimeException e) {
            log.warn("cache write failed for video {}: {}", video.getVideoId(), e.getMessage());
        }
    }

    private void invalidate(UUID videoId) {
        try {
            redis.delete(CACHE_PREFIX + videoId);
        } catch (RuntimeException e) {
            // Bounded by the TTL, which is why the TTL is short.
            log.warn("cache invalidation failed for video {}: {}", videoId, e.getMessage());
        }
    }

    private static int clampLimit(int limit) {
        if (limit <= 0) {
            return 20;
        }
        return Math.min(limit, MAX_BATCH);
    }

    /** Opaque keyset cursor: {@code (timestamp, videoId)}. */
    private record Cursor(Instant timestamp, UUID videoId) {

        static final Cursor EMPTY = new Cursor(null, null);

        String encode() {
            String raw = timestamp.toEpochMilli() + "|" + videoId;
            return Base64.getUrlEncoder().withoutPadding()
                    .encodeToString(raw.getBytes(java.nio.charset.StandardCharsets.UTF_8));
        }

        static Cursor decode(String encoded) {
            if (encoded == null || encoded.isBlank()) {
                return EMPTY;
            }
            try {
                String raw = new String(Base64.getUrlDecoder().decode(encoded),
                        java.nio.charset.StandardCharsets.UTF_8);
                int pipe = raw.indexOf('|');
                return new Cursor(Instant.ofEpochMilli(Long.parseLong(raw.substring(0, pipe))),
                        UUID.fromString(raw.substring(pipe + 1)));
            } catch (RuntimeException e) {
                // A malformed cursor restarts from the beginning rather than
                // failing: it came from a client, and a 500 helps nobody.
                return EMPTY;
            }
        }
    }
}
