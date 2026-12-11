package app.videoplatform.video.messaging;

import app.videoplatform.video.domain.Video;
import app.videoplatform.video.domain.VideoStatus;
import app.videoplatform.video.service.VideoService;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.google.cloud.pubsub.v1.AckReplyConsumer;
import com.google.protobuf.ByteString;
import com.google.pubsub.v1.PubsubMessage;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.ObjectProvider;

import java.util.List;
import java.util.UUID;

import static org.assertj.core.api.Assertions.assertThat;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyLong;
import static org.mockito.ArgumentMatchers.eq;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.never;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;

/**
 * The ack/nack split is the whole risk surface here.
 *
 * <p>Nacking something that can never succeed loops the message forever and
 * blocks the subscription behind it. Acking something transient silently loses
 * the status change, and the video stays `processing` with no error anywhere.
 */
class TranscodeEventConsumerTest {

    private static final UUID VIDEO_ID = UUID.fromString("11111111-1111-1111-1111-111111111111");

    private VideoService videos;
    private VideoEventPublisher events;
    private AckReplyConsumer reply;
    private TranscodeEventConsumer consumer;

    @BeforeEach
    @SuppressWarnings("unchecked")
    void setUp() {
        videos = mock(VideoService.class);
        events = mock(VideoEventPublisher.class);
        reply = mock(AckReplyConsumer.class);

        ObjectProvider<VideoEventPublisher> provider = mock(ObjectProvider.class);
        // ifAvailable runs the callback with the publisher, which is what the
        // consumer uses rather than injecting it directly — the publisher bean
        // only exists when messaging is enabled.
        org.mockito.Mockito.doAnswer(invocation -> {
            java.util.function.Consumer<VideoEventPublisher> callback = invocation.getArgument(0);
            callback.accept(events);
            return null;
        }).when(provider).ifAvailable(any());

        consumer = new TranscodeEventConsumer(
                videos, provider, new ObjectMapper(), "test-project", "test-sub", 1);
    }

    private static PubsubMessage message(String json) {
        return PubsubMessage.newBuilder().setData(ByteString.copyFromUtf8(json)).build();
    }

    private String readyEvent() {
        return """
                {
                  "video_id": "%s",
                  "status": "ready",
                  "hls_manifest": "%s/master.m3u8",
                  "dash_manifest": "%s/manifest.mpd",
                  "renditions": ["1080p", "720p"],
                  "duration_ms": 125000,
                  "ladder_version": 3
                }
                """.formatted(VIDEO_ID, VIDEO_ID, VIDEO_ID);
    }

    @Test
    void appliesAReadyEventAndAnnouncesIt() {
        // Mocked rather than constructed: Video's no-arg constructor is
        // protected for JPA, and this test only needs an identity to assert
        // that the exact instance read back is the one announced.
        Video video = mock(Video.class);
        when(videos.applyStatus(eq(VIDEO_ID), eq(VideoStatus.READY), any(), any(),
                any(), any(), any(), anyLong(), any())).thenReturn(true);
        when(videos.get(eq(VIDEO_ID), any())).thenReturn(video);

        consumer.receive(message(readyEvent()), reply);

        verify(videos).applyStatus(VIDEO_ID, VideoStatus.READY,
                VIDEO_ID + "/master.m3u8", VIDEO_ID + "/manifest.mpd",
                List.of("1080p", "720p"), null, 125_000L, 3L, null);
        verify(events).publishReady(video);
        verify(reply).ack();
    }

    @Test
    void doesNotReannounceOnRedelivery() {
        // applyStatus returns false when the transition already happened. Fanning
        // out again would push the same video back to the top of every
        // subscriber's feed on each retry.
        when(videos.applyStatus(any(), any(), any(), any(), any(), any(), any(), anyLong(), any()))
                .thenReturn(false);

        consumer.receive(message(readyEvent()), reply);

        verify(events, never()).publishReady(any());
        verify(reply).ack();
    }

    @Test
    void announcesOnlyOnReady() {
        String failed = """
                {"video_id": "%s", "status": "failed", "failure_reason": "bad codec"}
                """.formatted(VIDEO_ID);
        when(videos.applyStatus(any(), eq(VideoStatus.FAILED), any(), any(), any(), any(),
                any(), anyLong(), any())).thenReturn(true);

        consumer.receive(message(failed), reply);

        verify(events, never()).publishReady(any());
        verify(reply).ack();
    }

    @Test
    void acksAnEventWithNoVideoId() {
        consumer.receive(message("{\"status\": \"ready\"}"), reply);

        verify(videos, never()).applyStatus(any(), any(), any(), any(), any(), any(),
                any(), anyLong(), any());
        verify(reply).ack();
        verify(reply, never()).nack();
    }

    @Test
    void acksAMalformedVideoId() {
        // Unparseable, so retrying is pointless — it would loop forever.
        consumer.receive(message("{\"video_id\": \"not-a-uuid\", \"status\": \"ready\"}"), reply);

        verify(reply).ack();
        verify(reply, never()).nack();
    }

    @Test
    void acksWhenTheVideoNoLongerExists() {
        // Deleted between upload and transcode. The encode is wasted either way
        // and no retry brings the row back.
        when(videos.applyStatus(any(), any(), any(), any(), any(), any(), any(), anyLong(), any()))
                .thenThrow(new VideoService.VideoNotFoundException(VIDEO_ID));

        consumer.receive(message(readyEvent()), reply);

        verify(reply).ack();
        verify(reply, never()).nack();
    }

    @Test
    void nacksATransientFailure() {
        // A database blip must be retried, not acked away — acking would lose
        // the status change with nothing to show it happened.
        when(videos.applyStatus(any(), any(), any(), any(), any(), any(), any(), anyLong(), any()))
                .thenThrow(new IllegalStateException("connection pool exhausted"));

        consumer.receive(message(readyEvent()), reply);

        verify(reply).nack();
        verify(reply, never()).ack();
    }

    @Test
    void defaultsLadderVersionWhenAbsent() {
        String noLadder = """
                {"video_id": "%s", "status": "ready", "renditions": []}
                """.formatted(VIDEO_ID);
        when(videos.applyStatus(any(), any(), any(), any(), any(), any(), any(), anyLong(), any()))
                .thenReturn(false);

        consumer.receive(message(noLadder), reply);

        verify(videos).applyStatus(VIDEO_ID, VideoStatus.READY, null, null,
                List.of(), null, null, 1L, null);
        assertThat(true).isTrue();
    }
}
