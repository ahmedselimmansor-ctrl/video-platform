package app.videoplatform.video.service;

import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.stereotype.Component;

/**
 * Publishes videos whose scheduled time has arrived.
 *
 * <p>Polling rather than a timer per video: a scheduled publication may be
 * months away, and a pod restart must not lose it. Polling a small, indexed set
 * every minute is both cheaper and more durable than holding scheduled state in
 * memory.
 *
 * <p>Safe to run in every replica — publishing an already-public video is a
 * no-op, so replicas racing costs a wasted query, not a duplicate publication.
 */
@Component
public class ScheduledPublisher {

    private static final Logger log = LoggerFactory.getLogger(ScheduledPublisher.class);

    private final VideoService videos;

    public ScheduledPublisher(VideoService videos) {
        this.videos = videos;
    }

    @Scheduled(fixedDelayString = "${videoplatform.scheduled-publish.interval:60000}")
    public void publishDue() {
        try {
            int published = videos.publishDue();
            if (published > 0) {
                log.info("published {} scheduled videos", published);
            }
        } catch (RuntimeException e) {
            // Never let a scheduled task die: an uncaught exception cancels
            // future executions for the lifetime of the pod.
            log.error("scheduled publication failed", e);
        }
    }
}
