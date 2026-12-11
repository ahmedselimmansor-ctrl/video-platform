package app.videoplatform.video.web;

import app.videoplatform.common.ConsistencyToken;
import app.videoplatform.video.domain.Video;
import app.videoplatform.video.domain.Visibility;
import app.videoplatform.video.service.VideoService;
import jakarta.validation.Valid;
import jakarta.validation.constraints.Size;
import java.time.Instant;
import java.util.List;
import java.util.UUID;
import org.springframework.http.HttpHeaders;
import org.springframework.http.ResponseEntity;
import org.springframework.web.bind.annotation.DeleteMapping;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PatchMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.RequestBody;
import org.springframework.web.bind.annotation.RequestHeader;
import org.springframework.web.bind.annotation.RequestMapping;
import org.springframework.web.bind.annotation.RequestParam;
import org.springframework.web.bind.annotation.RestController;

@RestController
@RequestMapping("/v1")
public class VideoController {

    private static final String WRITE_TOKEN_HEADER = "X-Write-Token";

    private final VideoService videos;
    private final PlaybackUrlService playback;

    public VideoController(VideoService videos, PlaybackUrlService playback) {
        this.videos = videos;
        this.playback = playback;
    }

    public record UpdateVideoRequest(
            @Size(max = 200) String title,
            @Size(max = 5000) String description,
            String visibility,
            @Size(max = 50) String category,
            List<@Size(max = 50) String> tags,
            Boolean ageRestricted,
            Instant scheduledAt) {
    }

    public record VideoResponse(String videoId, String ownerId, String title, String description,
                                String visibility, String status, Long durationMs, String category,
                                List<String> tags, String thumbnailUrl, List<String> renditions,
                                boolean ageRestricted, String failureReason,
                                Instant publishedAt, Instant createdAt, Instant updatedAt) {

        static VideoResponse from(Video v) {
            return new VideoResponse(
                    v.getVideoId().toString(), v.getOwnerId().toString(), v.getTitle(), v.getDescription(),
                    v.getVisibility().toDatabase(), v.getStatus().toDatabase(), v.getDurationMs(),
                    v.getCategory(), v.getTags(), v.getThumbnailUrl(), v.getRenditions(),
                    v.isAgeRestricted(), v.getFailureReason(),
                    v.getPublishedAt(), v.getCreatedAt(), v.getUpdatedAt());
        }
    }

    public record PageResponse<T>(List<T> items, String nextCursor) {
    }

    @GetMapping("/videos/{videoId}")
    public ResponseEntity<VideoResponse> get(
            @PathVariable UUID videoId,
            @RequestHeader(name = WRITE_TOKEN_HEADER, required = false) String writeToken) {

        // Only present when the caller just wrote — see ConsistencyToken.
        ConsistencyToken token = ConsistencyToken.decode(writeToken).orElse(null);
        Video video = videos.get(videoId, token);

        return ResponseEntity.ok()
                .header(HttpHeaders.CACHE_CONTROL, cacheControlFor(video))
                .body(VideoResponse.from(video));
    }

    @GetMapping("/videos/{videoId}/playback")
    public PlaybackUrlService.PlaybackInfo playbackInfo(
            @PathVariable UUID videoId,
            @RequestHeader(name = "X-User-Id", required = false) String viewerId,
            @RequestHeader(name = "X-Forwarded-For", required = false) String forwardedFor) {

        Video video = videos.get(videoId, null);
        return playback.forViewer(video, parseUuid(viewerId), forwardedFor);
    }

    @PatchMapping("/videos/{videoId}")
    public ResponseEntity<VideoResponse> update(
            @PathVariable UUID videoId,
            @RequestHeader("X-User-Id") UUID actorId,
            @Valid @RequestBody UpdateVideoRequest body) {

        Video video = videos.updateMetadata(videoId, actorId,
                body.title(), body.description(),
                body.visibility() == null ? null : Visibility.fromDatabase(body.visibility()),
                body.category(), body.tags(), body.ageRestricted(), body.scheduledAt());

        // Hand back a token so the author's next read sees their own edit,
        // without forcing a strong read on everyone else.
        return ResponseEntity.ok()
                .header(WRITE_TOKEN_HEADER, ConsistencyToken.of(video.getUpdatedAt()).encode())
                .header(HttpHeaders.CACHE_CONTROL, "no-store")
                .body(VideoResponse.from(video));
    }

    @DeleteMapping("/videos/{videoId}")
    public ResponseEntity<Void> delete(@PathVariable UUID videoId,
                                       @RequestHeader("X-User-Id") UUID actorId) {
        videos.delete(videoId, actorId);
        return ResponseEntity.noContent().build();
    }

    @GetMapping("/channels/{ownerId}/videos")
    public PageResponse<VideoResponse> listChannelVideos(
            @PathVariable UUID ownerId,
            @RequestParam(defaultValue = "20") int limit,
            @RequestParam(required = false) String cursor,
            @RequestHeader(name = "X-User-Id", required = false) String viewerId) {

        // Drafts are only ever visible to the owner. The gateway cannot be the
        // only place this is enforced.
        boolean includeUnpublished = ownerId.equals(parseUuid(viewerId));

        VideoService.Page<Video> page = videos.listChannelVideos(ownerId, limit, cursor, includeUnpublished);
        return new PageResponse<>(page.items().stream().map(VideoResponse::from).toList(), page.nextCursor());
    }

    /**
     * Public, ready videos are cacheable at the edge; anything else must not be,
     * or a CDN will happily serve one user's private draft to the next viewer.
     */
    private static String cacheControlFor(Video video) {
        boolean publiclyCacheable = video.getVisibility() == Visibility.PUBLIC
                && video.getStatus() == app.videoplatform.video.domain.VideoStatus.READY;
        return publiclyCacheable ? "public, max-age=60, stale-while-revalidate=300" : "private, no-store";
    }

    private static UUID parseUuid(String value) {
        if (value == null || value.isBlank()) {
            return null;
        }
        try {
            return UUID.fromString(value);
        } catch (IllegalArgumentException e) {
            return null;
        }
    }
}
