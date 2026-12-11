package app.videoplatform.video.messaging;

import app.videoplatform.video.domain.Video;
import app.videoplatform.video.domain.VideoStatus;
import app.videoplatform.video.service.VideoService;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.google.cloud.pubsub.v1.AckReplyConsumer;
import com.google.cloud.pubsub.v1.Subscriber;
import com.google.pubsub.v1.ProjectSubscriptionName;
import com.google.pubsub.v1.PubsubMessage;
import jakarta.annotation.PreDestroy;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.ObjectProvider;
import org.springframework.beans.factory.annotation.Value;
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty;
import org.springframework.boot.context.event.ApplicationReadyEvent;
import org.springframework.context.event.EventListener;
import org.springframework.stereotype.Component;

import java.util.ArrayList;
import java.util.List;
import java.util.UUID;
import java.util.concurrent.TimeUnit;

/**
 * Applies transcode outcomes to the video catalogue.
 *
 * <p>This is the step that makes a video playable. transcode-service submits the
 * job and publishes the outcome; without a consumer the encode completes, the
 * manifests land in the bucket, and the row stays {@code processing} forever —
 * with nothing in any log to say why.
 *
 * <p>Delivery is at-least-once, so every path here has to tolerate being run
 * twice. {@link VideoService#applyStatus} is the guard: a repeated terminal
 * transition returns false and changes nothing.
 */
@Component
@ConditionalOnProperty(name = "videoplatform.messaging.enabled", havingValue = "true")
public class TranscodeEventConsumer {

    private static final Logger log = LoggerFactory.getLogger(TranscodeEventConsumer.class);

    private final VideoService videos;
    private final ObjectProvider<VideoEventPublisher> events;
    private final ObjectMapper mapper;
    private final String projectId;
    private final String subscriptionId;
    private final int parallelPullCount;

    private volatile Subscriber subscriber;

    public TranscodeEventConsumer(
            VideoService videos,
            ObjectProvider<VideoEventPublisher> events,
            ObjectMapper mapper,
            @Value("${videoplatform.messaging.project-id}") String projectId,
            @Value("${videoplatform.messaging.transcoded-subscription}") String subscriptionId,
            @Value("${videoplatform.messaging.parallel-pull-count:2}") int parallelPullCount) {
        this.videos = videos;
        this.events = events;
        this.mapper = mapper;
        this.projectId = projectId;
        this.subscriptionId = subscriptionId;
        this.parallelPullCount = parallelPullCount;
    }

    /**
     * Starts pulling only once the context is fully up.
     *
     * <p>Starting in a constructor or {@code @PostConstruct} would begin handling
     * messages while beans around it are still initialising — and a message
     * that arrives before the datasource is ready fails for a reason that has
     * nothing to do with the message.
     */
    @EventListener(ApplicationReadyEvent.class)
    public void start() {
        ProjectSubscriptionName name = ProjectSubscriptionName.of(projectId, subscriptionId);

        subscriber = Subscriber.newBuilder(name, this::receive)
                .setParallelPullCount(parallelPullCount)
                // Bounded in-flight work. A saturated pod stops leasing and the
                // backlog grows, which is the signal the autoscaler reads.
                // Unbounded, it accepts everything, buffers it, and gets
                // OOM-killed — turning a slowdown into lost messages.
                .setFlowControlSettings(com.google.api.gax.batching.FlowControlSettings.newBuilder()
                        .setMaxOutstandingElementCount(100L)
                        .setMaxOutstandingRequestBytes(32L * 1024 * 1024)
                        .build())
                .build();

        subscriber.startAsync().awaitRunning();
        log.info("consuming transcode outcomes from {}", subscriptionId);
    }

    @PreDestroy
    public void stop() {
        Subscriber current = subscriber;
        if (current == null) {
            return;
        }
        // Bounded: shutdown must finish inside the pod's termination grace
        // period, or the kubelet SIGKILLs it and in-flight messages are
        // redelivered rather than acked.
        current.stopAsync();
        try {
            current.awaitTerminated(20, TimeUnit.SECONDS);
        } catch (Exception e) {
            log.warn("subscriber did not stop cleanly", e);
        }
    }

    void receive(PubsubMessage message, AckReplyConsumer reply) {
        try {
            JsonNode event = mapper.readTree(message.getData().toStringUtf8());

            String rawVideoId = text(event, "video_id");
            String rawStatus = text(event, "status");
            if (rawVideoId == null || rawStatus == null) {
                // Unprocessable, not transient. Nacking would redeliver it
                // forever; acking sends it to the DLQ via the delivery-attempt
                // path instead.
                log.error("transcode event missing video_id or status, dropping: {}", event);
                reply.ack();
                return;
            }

            UUID videoId = UUID.fromString(rawVideoId);
            VideoStatus status = VideoStatus.fromDatabase(rawStatus);

            boolean changed = videos.applyStatus(
                    videoId,
                    status,
                    text(event, "hls_manifest"),
                    text(event, "dash_manifest"),
                    strings(event.get("renditions")),
                    text(event, "thumbnail_url"),
                    event.hasNonNull("duration_ms") ? event.get("duration_ms").asLong() : null,
                    event.hasNonNull("ladder_version") ? event.get("ladder_version").asLong() : 1L,
                    text(event, "failure_reason"));

            // Announced only on the transition, never on a redelivery. Emitting
            // per message would fan the same video out to every subscriber's
            // feed again on each retry.
            if (changed && status == VideoStatus.READY) {
                Video video = videos.get(videoId, null);
                events.ifAvailable(publisher -> publisher.publishReady(video));
            }

            reply.ack();
        } catch (IllegalArgumentException e) {
            log.error("malformed transcode event, dropping", e);
            reply.ack();
        } catch (VideoService.VideoNotFoundException e) {
            // The video was deleted between upload and transcode. The encode is
            // wasted either way, and retrying cannot bring the row back.
            log.warn("transcode event for a video that no longer exists, dropping", e);
            reply.ack();
        } catch (Exception e) {
            // Anything else — a database blip, a lock timeout — is worth
            // retrying, so nack and let Pub/Sub redeliver with backoff.
            log.error("applying transcode event failed, nacking", e);
            reply.nack();
        }
    }

    private static String text(JsonNode node, String field) {
        JsonNode value = node.get(field);
        return value == null || value.isNull() ? null : value.asText();
    }

    private static List<String> strings(JsonNode array) {
        if (array == null || !array.isArray()) {
            return List.of();
        }
        List<String> values = new ArrayList<>(array.size());
        array.forEach(element -> values.add(element.asText()));
        return values;
    }
}
