package app.videoplatform.video.domain;

public enum VideoStatus {
    DRAFT,
    UPLOADING,
    PROCESSING,
    READY,
    FAILED,
    /** Removed by moderation. */
    BLOCKED,
    DELETED;

    /**
     * A terminal status will not change on its own. The transcode pipeline
     * checks this before applying a status update, so a late event cannot
     * resurrect a video a moderator has already blocked.
     */
    public boolean isTerminal() {
        return this == READY || this == FAILED || this == BLOCKED || this == DELETED;
    }

    public String toDatabase() {
        return name().toLowerCase();
    }

    public static VideoStatus fromDatabase(String value) {
        if (value == null || value.isBlank()) {
            return DRAFT;
        }
        try {
            return valueOf(value.trim().toUpperCase());
        } catch (IllegalArgumentException e) {
            return DRAFT;
        }
    }
}
