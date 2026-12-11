package app.videoplatform.video.messaging;

import app.videoplatform.video.domain.Video;
import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.google.api.core.ApiFuture;
import com.google.cloud.pubsub.v1.Publisher;
import com.google.protobuf.ByteString;
import com.google.pubsub.v1.PubsubMessage;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.boot.autoconfigure.condition.ConditionalOnBean;
import org.springframework.stereotype.Component;

import java.util.LinkedHashMap;
import java.util.Map;

/**
 * Publishes {@code video.published} once a video becomes playable.
 *
 * <p>This exists because {@code video.transcoded} cannot serve the fan-out. That
 * event is produced by transcode-service, which knows renditions and durations
 * but not who owns the video or what it is called — and the feed needs a title
 * and a thumbnail to render a row. Rather than have feed-service call back here
 * for every event, which would put video-service's availability in the fan-out
 * path, the service that owns the metadata emits it.
 */
@Component
@ConditionalOnBean(Publisher.class)
public class VideoEventPublisher {

    private static final Logger log = LoggerFactory.getLogger(VideoEventPublisher.class);

    private final Publisher publisher;
    private final ObjectMapper mapper;

    public VideoEventPublisher(Publisher publisher, ObjectMapper mapper) {
        this.publisher = publisher;
        this.mapper = mapper;
    }

    /**
     * Announces a newly playable video.
     *
     * <p>Failures are logged, not thrown. The caller has already committed the
     * status change, so throwing here would nack a message whose work is done
     * and re-run it — and {@code applyStatus} would return false the second
     * time, meaning the retry could never republish anyway.
     */
    public void publishReady(Video video) {
        Map<String, Object> payload = new LinkedHashMap<>();
        payload.put("video_id", video.getVideoId().toString());
        payload.put("owner_id", video.getOwnerId().toString());
        payload.put("title", video.getTitle());
        payload.put("thumbnail_url", video.getThumbnailUrl());
        payload.put("duration_ms", video.getDurationMs());
        payload.put("visibility", video.getVisibility());
        payload.put("published_at", video.getPublishedAt());

        try {
            PubsubMessage message = PubsubMessage.newBuilder()
                    .setData(ByteString.copyFromUtf8(mapper.writeValueAsString(payload)))
                    .setOrderingKey(video.getVideoId().toString())
                    // Subscription filters match on attributes, not on the body,
                    // so a subscriber that wants only public videos can say so
                    // server-side instead of receiving every one and discarding
                    // most of them.
                    .putAttributes("video_id", video.getVideoId().toString())
                    .putAttributes("visibility", String.valueOf(video.getVisibility()))
                    .build();

            ApiFuture<String> result = publisher.publish(message);
            result.get();
            log.info("announced video {} as published", video.getVideoId());
        } catch (JsonProcessingException e) {
            log.error("encoding video.published for {}", video.getVideoId(), e);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            log.warn("interrupted announcing video {}", video.getVideoId());
        } catch (Exception e) {
            log.error("announcing video {} failed; the feed will not see it until "
                    + "a later status change republishes", video.getVideoId(), e);
        }
    }
}
