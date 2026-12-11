package app.videoplatform.video.domain;

public enum Visibility {
    PUBLIC,
    /** Playable by anyone with the link, but excluded from feeds and search. */
    UNLISTED,
    PRIVATE,
    /** Public from scheduledAt onwards; owner-only before then. */
    SCHEDULED;

    public String toDatabase() {
        return name().toLowerCase();
    }

    public static Visibility fromDatabase(String value) {
        if (value == null || value.isBlank()) {
            return PRIVATE;
        }
        try {
            return valueOf(value.trim().toUpperCase());
        } catch (IllegalArgumentException e) {
            // An unrecognised value must fail closed: a video whose visibility
            // we cannot parse is private, never public.
            return PRIVATE;
        }
    }
}
