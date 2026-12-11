package app.videoplatform.identity.repo;

import app.videoplatform.identity.domain.User;
import java.util.Collection;
import java.util.List;
import java.util.Optional;
import java.util.UUID;
import org.springframework.data.jpa.repository.JpaRepository;

public interface UserRepository extends JpaRepository<User, UUID> {

    Optional<User> findByHandleIgnoreCase(String handle);

    Optional<User> findByEmailIgnoreCase(String email);

    boolean existsByHandleIgnoreCase(String handle);

    boolean existsByEmailIgnoreCase(String email);

    /**
     * Batched lookup for rendering comment threads and feeds. Without it, a page
     * of 20 comments is 20 round trips.
     */
    List<User> findByUserIdIn(Collection<UUID> userIds);
}
