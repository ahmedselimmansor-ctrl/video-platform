package app.videoplatform.video.domain;

import static org.assertj.core.api.Assertions.assertThat;

import java.time.Instant;
import java.util.List;
import java.util.UUID;
import org.junit.jupiter.api.DisplayName;
import org.junit.jupiter.api.Test;

class VideoTest {

    private static final UUID OWNER = UUID.randomUUID();
    private static final UUID VIEWER = UUID.randomUUID();

    private static Video ready(Visibility visibility) {
        Video v = Video.create(UUID.randomUUID(), OWNER, "Clip", visibility);
        v.markReady("hls", "dash", List.of("360p", "720p"), "thumb", 60_000L, 1);
        return v;
    }

    @Test
    @DisplayName("applying READY twice does not move publishedAt")
    void markReadyIsIdempotent() {
        Video video = Video.create(UUID.randomUUID(), OWNER, "Clip", Visibility.PUBLIC);

        assertThat(video.markReady("hls", "dash", List.of("720p"), "thumb", 60_000L, 1)).isTrue();
        Instant firstPublish = video.getPublishedAt();

        // The pipeline delivers at least once. Republishing would reorder this
        // video in every subscriber's feed on a redelivery.
        assertThat(video.markReady("hls2", "dash2", List.of("1080p"), "thumb2", 90_000L, 2)).isFalse();
        assertThat(video.getPublishedAt()).isEqualTo(firstPublish);
        assertThat(video.getHlsManifest()).isEqualTo("hls");
    }

    @Test
    void markFailedIsIdempotent() {
        Video video = Video.create(UUID.randomUUID(), OWNER, "Clip", Visibility.PRIVATE);

        assertThat(video.markFailed("unsupported codec")).isTrue();
        assertThat(video.markFailed("something else")).isFalse();
        assertThat(video.getFailureReason()).isEqualTo("unsupported codec");
    }

    @Test
    @DisplayName("a late PROCESSING event cannot resurrect a terminal video")
    void processingDoesNotOverrideTerminalStatus() {
        Video video = Video.create(UUID.randomUUID(), OWNER, "Clip", Visibility.PUBLIC);
        video.markReady("hls", "dash", List.of("720p"), "thumb", 60_000L, 1);

        video.markProcessing();

        assertThat(video.getStatus()).isEqualTo(VideoStatus.READY);
    }

    @Test
    void publicReadyVideoIsPlayableByAnyone() {
        assertThat(ready(Visibility.PUBLIC).isPlayableBy(VIEWER)).isTrue();
        assertThat(ready(Visibility.PUBLIC).isPlayableBy(null)).isTrue();
    }

    @Test
    void unlistedVideoIsPlayableWithTheLink() {
        assertThat(ready(Visibility.UNLISTED).isPlayableBy(VIEWER)).isTrue();
    }

    @Test
    void privateVideoIsOwnerOnly() {
        Video video = ready(Visibility.PRIVATE);

        assertThat(video.isPlayableBy(OWNER)).isTrue();
        assertThat(video.isPlayableBy(VIEWER)).isFalse();
        assertThat(video.isPlayableBy(null)).isFalse();
    }

    @Test
    @DisplayName("a scheduled video is owner-only until its time arrives")
    void scheduledVideoRespectsItsSchedule() {
        Video future = ready(Visibility.SCHEDULED);
        future.applyMetadata(null, null, null, null, null, null, Instant.now().plusSeconds(3600));

        // The owner must be able to preview before anyone else can watch.
        assertThat(future.isPlayableBy(OWNER)).isTrue();
        assertThat(future.isPlayableBy(VIEWER)).isFalse();

        Video past = ready(Visibility.SCHEDULED);
        past.applyMetadata(null, null, null, null, null, null, Instant.now().minusSeconds(60));
        assertThat(past.isPlayableBy(VIEWER)).isTrue();
    }

    @Test
    void unreadyVideoIsNeverPlayable() {
        Video draft = Video.create(UUID.randomUUID(), OWNER, "Clip", Visibility.PUBLIC);

        assertThat(draft.isPlayableBy(OWNER)).isFalse();
        assertThat(draft.isPlayableBy(VIEWER)).isFalse();
    }

    @Test
    void deletedVideoIsNeverPlayable() {
        Video video = ready(Visibility.PUBLIC);
        video.softDelete();

        assertThat(video.isPlayableBy(OWNER)).isFalse();
    }

    @Test
    @DisplayName("an unrecognised visibility fails closed to private")
    void unknownVisibilityFailsClosed() {
        // A bad migration or a newer writer must never accidentally make a
        // video public.
        assertThat(Visibility.fromDatabase("nonsense")).isEqualTo(Visibility.PRIVATE);
        assertThat(Visibility.fromDatabase(null)).isEqualTo(Visibility.PRIVATE);
        assertThat(Visibility.fromDatabase("")).isEqualTo(Visibility.PRIVATE);
    }

    @Test
    @DisplayName("switching a ready video to public sets publishedAt once")
    void becomingPublicSetsPublishedAt() {
        Video video = ready(Visibility.PRIVATE);
        assertThat(video.getPublishedAt()).isNull();

        video.applyMetadata(null, null, Visibility.PUBLIC, null, null, null, null);
        Instant published = video.getPublishedAt();
        assertThat(published).isNotNull();

        // Toggling private and back must not reorder it in subscriber feeds.
        video.applyMetadata(null, null, Visibility.PRIVATE, null, null, null, null);
        video.applyMetadata(null, null, Visibility.PUBLIC, null, null, null, null);
        assertThat(video.getPublishedAt()).isEqualTo(published);
    }

    @Test
    @DisplayName("a partial update leaves unnamed fields alone")
    void partialUpdateDoesNotBlankOtherFields() {
        Video video = ready(Visibility.PUBLIC);
        video.applyMetadata("Original", "Original description", null, "music",
                List.of("a", "b"), null, null);

        video.applyMetadata("New title", null, null, null, null, null, null);

        // A client that does not know about a field must not be able to erase it.
        assertThat(video.getTitle()).isEqualTo("New title");
        assertThat(video.getDescription()).isEqualTo("Original description");
        assertThat(video.getCategory()).isEqualTo("music");
        assertThat(video.getTags()).containsExactly("a", "b");
    }
}
