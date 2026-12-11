package app.videoplatform.identity.service;

import app.videoplatform.identity.domain.User;
import app.videoplatform.identity.repo.UserRepository;
import java.util.Locale;
import java.util.Optional;
import java.util.UUID;
import java.util.regex.Pattern;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.security.crypto.password.PasswordEncoder;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

/** Registration, login, and session lifecycle. */
@Service
public class AuthService {

    private static final Logger log = LoggerFactory.getLogger(AuthService.class);

    /**
     * Handles are a public namespace, so the character set is deliberately
     * narrow: no lookalike Unicode, no leading or trailing punctuation, nothing
     * that renders ambiguously next to another handle.
     */
    private static final Pattern HANDLE = Pattern.compile("^[a-z0-9](?:[a-z0-9_.]{1,28}[a-z0-9])$");
    private static final Pattern EMAIL = Pattern.compile("^[^@\\s]+@[^@\\s]+\\.[^@\\s]{2,}$");
    private static final int MIN_PASSWORD_LENGTH = 12;

    private final UserRepository users;
    private final TokenService tokens;
    private final PasswordEncoder passwordEncoder;

    public AuthService(UserRepository users, TokenService tokens, PasswordEncoder passwordEncoder) {
        this.users = users;
        this.tokens = tokens;
        this.passwordEncoder = passwordEncoder;
    }

    public static class AuthenticationFailedException extends RuntimeException {
        @java.io.Serial
        private static final long serialVersionUID = 1L;

        public AuthenticationFailedException(String message) {
            super(message);
        }
    }

    public static class RegistrationException extends RuntimeException {
        @java.io.Serial
        private static final long serialVersionUID = 1L;

        private final String field;

        public RegistrationException(String field, String message) {
            super(message);
            this.field = field;
        }

        public String field() {
            return field;
        }
    }

    public record Session(User user, TokenService.TokenPair tokens) {
    }

    @Transactional
    public Session register(String handle, String email, String displayName, String password,
                            String userAgent, String ipPrefix) {
        String normalisedHandle = normalise(handle);
        String normalisedEmail = normalise(email);

        validateHandle(normalisedHandle);
        validateEmail(normalisedEmail);
        validatePassword(password);

        if (users.existsByHandleIgnoreCase(normalisedHandle)) {
            throw new RegistrationException("handle", "that handle is taken");
        }
        if (users.existsByEmailIgnoreCase(normalisedEmail)) {
            // Registration necessarily reveals whether an email is in use — the
            // account cannot be created twice. Login does not, which is where
            // the enumeration risk actually matters.
            throw new RegistrationException("email", "an account with that email already exists");
        }

        User user = users.save(User.create(
                normalisedHandle,
                normalisedEmail,
                displayName == null || displayName.isBlank() ? normalisedHandle : displayName.trim(),
                passwordEncoder.encode(password)));

        log.info("registered user {}", user.getUserId());
        return new Session(user, tokens.issuePair(user, userAgent, ipPrefix));
    }

    @Transactional
    public Session login(String identifier, String password, String userAgent, String ipPrefix) {
        String normalised = normalise(identifier);
        Optional<User> found = normalised.contains("@")
                ? users.findByEmailIgnoreCase(normalised)
                : users.findByHandleIgnoreCase(normalised);

        // Hash against a dummy value when the user does not exist so the
        // response time does not reveal which accounts are real.
        if (found.isEmpty()) {
            passwordEncoder.matches(password, "$2a$10$invalidsaltinvalidsaltinvalidsaltinvalidsaltinv");
            throw new AuthenticationFailedException("invalid credentials");
        }

        User user = found.get();
        if (user.getPasswordHash() == null) {
            // OAuth-only account; there is no password to check.
            throw new AuthenticationFailedException("invalid credentials");
        }
        if (!passwordEncoder.matches(password, user.getPasswordHash())) {
            throw new AuthenticationFailedException("invalid credentials");
        }
        if (!user.isActive()) {
            throw new AuthenticationFailedException("this account is not active");
        }

        return new Session(user, tokens.issuePair(user, userAgent, ipPrefix));
    }

    @Transactional
    public Session refresh(String refreshToken, String userAgent, String ipPrefix) {
        // Resolve the owner through the stored hash rather than the token's
        // family prefix: only a token we actually issued resolves at all.
        UUID userId = tokens.ownerOf(refreshToken)
                .orElseThrow(() -> new TokenService.InvalidRefreshTokenException("unknown refresh token"));

        User user = users.findById(userId)
                .orElseThrow(() -> new TokenService.InvalidRefreshTokenException("unknown user"));
        if (!user.isActive()) {
            tokens.revokeAllSessions(user.getUserId());
            throw new AuthenticationFailedException("this account is not active");
        }

        return new Session(user, tokens.rotate(refreshToken, user, userAgent, ipPrefix));
    }

    @Transactional
    public void logout(String refreshToken) {
        tokens.revokeFamilyOf(refreshToken);
    }

    /** Force-logout everywhere: revokes refresh families and moves the watermark. */
    @Transactional
    public void logoutEverywhere(UUID userId) {
        users.findById(userId).ifPresent(user -> {
            user.revokeAllTokens();
            users.save(user);
        });
        tokens.revokeAllSessions(userId);
    }

    private static void validateHandle(String handle) {
        if (!HANDLE.matcher(handle).matches()) {
            throw new RegistrationException("handle",
                    "handles are 3-30 characters, lowercase letters, digits, dots and underscores, "
                            + "and cannot start or end with punctuation");
        }
    }

    private static void validateEmail(String email) {
        if (!EMAIL.matcher(email).matches() || email.length() > 320) {
            throw new RegistrationException("email", "that does not look like an email address");
        }
    }

    private static void validatePassword(String password) {
        if (password == null || password.length() < MIN_PASSWORD_LENGTH) {
            // Length beats composition rules: a long passphrase has more
            // entropy than a short string with a symbol bolted on.
            throw new RegistrationException("password",
                    "passwords must be at least " + MIN_PASSWORD_LENGTH + " characters");
        }
        if (password.length() > 200) {
            // BCrypt truncates past 72 bytes, and an unbounded input is a cheap
            // way to make us burn CPU hashing it.
            throw new RegistrationException("password", "passwords must be at most 200 characters");
        }
    }

    private static String normalise(String value) {
        return value == null ? "" : value.trim().toLowerCase(Locale.ROOT);
    }
}
