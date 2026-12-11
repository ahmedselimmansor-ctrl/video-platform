package app.videoplatform.video.repo;

import app.videoplatform.video.domain.Video;
import java.time.Instant;
import java.util.Collection;
import java.util.List;
import java.util.Optional;
import java.util.UUID;
import org.springframework.data.domain.Limit;
import org.springframework.data.jpa.repository.JpaRepository;
import org.springframework.data.jpa.repository.Query;
import org.springframework.data.repository.query.Param;

public interface VideoRepository extends JpaRepository<Video, UUID> {

    @Query("SELECT v FROM Video v WHERE v.videoId = :id AND v.deletedAt IS NULL")
    Optional<Video> findActiveById(@Param("id") UUID id);

    @Query("SELECT v FROM Video v WHERE v.videoId IN :ids AND v.deletedAt IS NULL")
    List<Video> findActiveByIds(@Param("ids") Collection<UUID> ids);

    /**
     * A channel's public videos, newest first.
     *
     * <p>Keyset pagination, not offset: an offset drifts as videos are
     * published underneath the reader and gets slower the deeper you page.
     * Paging on {@code (publishedAt, videoId)} is stable and uses the index.
     */
    @Query("""
            SELECT v FROM Video v
             WHERE v.ownerId = :ownerId
               AND v.deletedAt IS NULL
               AND v.status = 'ready'
               AND v.visibility = 'public'
               AND v.publishedAt IS NOT NULL
               AND (:cursorPublishedAt IS NULL
                    OR v.publishedAt < :cursorPublishedAt
                    OR (v.publishedAt = :cursorPublishedAt AND v.videoId < :cursorVideoId))
             ORDER BY v.publishedAt DESC, v.videoId DESC
            """)
    List<Video> findPublishedByOwner(@Param("ownerId") UUID ownerId,
                                     @Param("cursorPublishedAt") Instant cursorPublishedAt,
                                     @Param("cursorVideoId") UUID cursorVideoId,
                                     Limit limit);

    /** Everything on a channel, including drafts. Owner and moderators only. */
    @Query("""
            SELECT v FROM Video v
             WHERE v.ownerId = :ownerId
               AND v.deletedAt IS NULL
               AND (:cursorCreatedAt IS NULL
                    OR v.createdAt < :cursorCreatedAt
                    OR (v.createdAt = :cursorCreatedAt AND v.videoId < :cursorVideoId))
             ORDER BY v.createdAt DESC, v.videoId DESC
            """)
    List<Video> findAllByOwner(@Param("ownerId") UUID ownerId,
                               @Param("cursorCreatedAt") Instant cursorCreatedAt,
                               @Param("cursorVideoId") UUID cursorVideoId,
                               Limit limit);

    /**
     * Scheduled videos whose time has arrived. Polled by the publisher job —
     * a scheduled video becomes public on its own schedule, independent of when
     * transcoding finished.
     */
    @Query("""
            SELECT v FROM Video v
             WHERE v.visibility = 'scheduled'
               AND v.status = 'ready'
               AND v.scheduledAt IS NOT NULL
               AND v.scheduledAt <= :now
               AND v.deletedAt IS NULL
            """)
    List<Video> findDueForPublication(@Param("now") Instant now, Limit limit);
}
