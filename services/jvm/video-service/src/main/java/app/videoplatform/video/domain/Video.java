package app.videoplatform.video.domain;

import jakarta.persistence.Column;
import jakarta.persistence.Entity;
import jakarta.persistence.Id;
import jakarta.persistence.Table;
import java.time.Instant;
import java.util.List;
import java.util.UUID;
import org.hibernate.annotations.JdbcTypeCode;
import org.hibernate.type.SqlTypes;

@Entity
@Table(name = "videos")
public class Video {

    @Id
    @Column(name = "video_id", nullable = false, updatable = false)
    private UUID videoId;

    @Column(name = "owner_id", nullable = false)
    private UUID ownerId;

    @Column(nullable = false, length = 200)
    private String title;

    @Column(length = 5000)
    private String description;

    @Column(nullable = false, length = 20)
    private String visibility = Visibility.PRIVATE.toDatabase();

    @Column(nullable = false, length = 20)
    private String status = VideoStatus.DRAFT.toDatabase();

    @Column(name = "duration_ms")
    private Long durationMs;

    @Column(length = 50)
    private String category;

    @JdbcTypeCode(SqlTypes.ARRAY)
    @Column(columnDefinition = "text[]")
    private List<String> tags = List.of();

    @Column(length = 10)
    private String language;

    @Column(name = "age_restricted", nullable = false)
    private boolean ageRestricted;

    @Column(name = "made_for_kids", nullable = false)
    private boolean madeForKids;

    @Column(name = "source_object")
    private String sourceObject;

    @Column(name = "hls_manifest")
    private String hlsManifest;

    @Column(name = "dash_manifest")
    private String dashManifest;

    @Column(name = "thumbnail_url")
    private String thumbnailUrl;

    @JdbcTypeCode(SqlTypes.ARRAY)
    @Column(columnDefinition = "text[]")
    private List<String> renditions = List.of();

    @Column(name = "ladder_version", nullable = false)
    private long ladderVersion = 1;

    @Column(name = "failure_reason")
    private String failureReason;

    @Column(name = "published_at")
    private Instant publishedAt;

    @Column(name = "scheduled_at")
    private Instant scheduledAt;

    @Column(name = "created_at", nullable = false, updatable = false)
    private Instant createdAt;

    @Column(name = "updated_at", nullable = false)
    private Instant updatedAt;

    @Column(name = "deleted_at")
    private Instant deletedAt;

    protected Video() {
        // JPA
    }

    public static Video create(UUID videoId, UUID ownerId, String title, Visibility visibility) {
        Video v = new Video();
        Instant now = Instant.now();
        v.videoId = videoId;
        v.ownerId = ownerId;
        v.title = title;
        v.visibility = visibility.toDatabase();
        v.status = VideoStatus.DRAFT.toDatabase();
        v.createdAt = now;
        v.updatedAt = now;
        return v;
    }

    /**
     * Applies the terminal result of a transcode job.
     *
     * <p>Idempotent by design: the pipeline delivers at least once, so applying
     * the same READY twice must not republish the video or move
     * {@code publishedAt}, which would reorder it in every subscriber's feed.
     */
    public boolean markReady(String hls, String dash, List<String> renditions,
                             String thumbnailUrl, Long durationMs, long ladderVersion) {
        if (VideoStatus.fromDatabase(status) == VideoStatus.READY) {
            return false;
        }
        this.status = VideoStatus.READY.toDatabase();
        this.hlsManifest = hls;
        this.dashManifest = dash;
        this.renditions = renditions == null ? List.of() : List.copyOf(renditions);
        this.thumbnailUrl = thumbnailUrl;
        this.durationMs = durationMs;
        this.ladderVersion = ladderVersion;
        this.failureReason = null;
        this.updatedAt = Instant.now();

        // A scheduled video becomes visible on its own schedule, not the
        // moment transcoding happens to finish.
        if (getVisibility() == Visibility.PUBLIC && publishedAt == null) {
            this.publishedAt = this.updatedAt;
        }
        return true;
    }

    public boolean markFailed(String reason) {
        if (VideoStatus.fromDatabase(status) == VideoStatus.FAILED) {
            return false;
        }
        this.status = VideoStatus.FAILED.toDatabase();
        this.failureReason = reason;
        this.updatedAt = Instant.now();
        return true;
    }

    public void markProcessing() {
        if (VideoStatus.fromDatabase(status).isTerminal()) {
            return;
        }
        this.status = VideoStatus.PROCESSING.toDatabase();
        this.updatedAt = Instant.now();
    }

    public void softDelete() {
        this.status = VideoStatus.DELETED.toDatabase();
        this.deletedAt = Instant.now();
        this.updatedAt = this.deletedAt;
    }

    /** Whether a given viewer may watch this video. */
    public boolean isPlayableBy(UUID viewerId) {
        if (VideoStatus.fromDatabase(status) != VideoStatus.READY || deletedAt != null) {
            return false;
        }
        return switch (getVisibility()) {
            case PUBLIC, UNLISTED -> true;
            // Private and not-yet-live scheduled videos are owner-only. The
            // owner has to be able to preview before anyone else can watch.
            case PRIVATE -> ownerId.equals(viewerId);
            case SCHEDULED -> ownerId.equals(viewerId)
                    || (scheduledAt != null && Instant.now().isAfter(scheduledAt));
        };
    }

    public void applyMetadata(String title, String description, Visibility visibility,
                              String category, List<String> tags, Boolean ageRestricted,
                              Instant scheduledAt) {
        if (title != null) {
            this.title = title;
        }
        if (description != null) {
            this.description = description;
        }
        if (visibility != null) {
            boolean becomingPublic = visibility == Visibility.PUBLIC && getVisibility() != Visibility.PUBLIC;
            this.visibility = visibility.toDatabase();
            if (becomingPublic && publishedAt == null
                    && VideoStatus.fromDatabase(status) == VideoStatus.READY) {
                this.publishedAt = Instant.now();
            }
        }
        if (category != null) {
            this.category = category;
        }
        if (tags != null) {
            this.tags = List.copyOf(tags);
        }
        if (ageRestricted != null) {
            this.ageRestricted = ageRestricted;
        }
        if (scheduledAt != null) {
            this.scheduledAt = scheduledAt;
        }
        this.updatedAt = Instant.now();
    }

    public UUID getVideoId() {
        return videoId;
    }

    public UUID getOwnerId() {
        return ownerId;
    }

    public String getTitle() {
        return title;
    }

    public String getDescription() {
        return description;
    }

    public Visibility getVisibility() {
        return Visibility.fromDatabase(visibility);
    }

    public VideoStatus getStatus() {
        return VideoStatus.fromDatabase(status);
    }

    public Long getDurationMs() {
        return durationMs;
    }

    public String getCategory() {
        return category;
    }

    public List<String> getTags() {
        return tags == null ? List.of() : tags;
    }

    public String getLanguage() {
        return language;
    }

    public boolean isAgeRestricted() {
        return ageRestricted;
    }

    public boolean isMadeForKids() {
        return madeForKids;
    }

    public String getHlsManifest() {
        return hlsManifest;
    }

    public String getDashManifest() {
        return dashManifest;
    }

    public String getThumbnailUrl() {
        return thumbnailUrl;
    }

    public List<String> getRenditions() {
        return renditions == null ? List.of() : renditions;
    }

    public long getLadderVersion() {
        return ladderVersion;
    }

    public String getFailureReason() {
        return failureReason;
    }

    public Instant getPublishedAt() {
        return publishedAt;
    }

    public Instant getScheduledAt() {
        return scheduledAt;
    }

    public Instant getCreatedAt() {
        return createdAt;
    }

    public Instant getUpdatedAt() {
        return updatedAt;
    }

    public Instant getDeletedAt() {
        return deletedAt;
    }
}
