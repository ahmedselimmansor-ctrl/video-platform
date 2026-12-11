package app.videoplatform.video.messaging;

import com.google.cloud.pubsub.v1.Publisher;
import com.google.pubsub.v1.TopicName;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.annotation.Value;
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;

import java.io.IOException;

/**
 * Pub/Sub wiring for the transcode callback path.
 *
 * <p>Everything here is conditional on {@code videoplatform.messaging.enabled}. Tests and
 * local development run without GCP credentials, and a Subscriber that cannot
 * authenticate fails the whole application context rather than the one feature
 * it belongs to — so it is absent by default and switched on in the deployed
 * manifests, rather than present and failing.
 */
@Configuration
@ConditionalOnProperty(name = "videoplatform.messaging.enabled", havingValue = "true")
public class MessagingConfig {

    private static final Logger log = LoggerFactory.getLogger(MessagingConfig.class);

    @Bean(destroyMethod = "shutdown")
    public Publisher videoPublishedPublisher(
            @Value("${videoplatform.messaging.project-id}") String projectId,
            @Value("${videoplatform.messaging.video-published-topic}") String topic) throws IOException {

        log.info("publishing video lifecycle events to {}", topic);
        return Publisher.newBuilder(TopicName.of(projectId, topic))
                // Ordered by video_id so a video's own lifecycle events stay in
                // order without serialising unrelated videos against each other.
                .setEnableMessageOrdering(true)
                .build();
    }
}
