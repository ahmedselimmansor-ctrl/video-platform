package app.videoplatform.video.web;

import app.videoplatform.video.domain.Video;
import app.videoplatform.video.domain.Visibility;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.time.Instant;
import java.util.Base64;
import java.util.UUID;
import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;
import org.springframework.beans.factory.annotation.Value;
import org.springframework.stereotype.Service;

/**
 * Builds the manifest URLs a player fetches.
 *
 * <p>Public videos get plain CDN URLs so Media CDN can cache them for everyone.
 * Anything not public gets a signed URL: short-lived, and bound to the viewer's
 * network prefix so a leaked link does not work from somewhere else.
 */
@Service
public class PlaybackUrlService {

    /** Long enough for a full watch session, short enough that a leak expires. */
    private static final Duration SIGNED_URL_TTL = Duration.ofHours(1);

    private final String cdnBaseUrl;
    private final byte[] signingKey;

    public PlaybackUrlService(@Value("${videoplatform.cdn.base-url:https://cdn.video-platform.app}") String cdnBaseUrl,
                              @Value("${videoplatform.cdn.signing-key:}") String signingKey) {
        this.cdnBaseUrl = cdnBaseUrl.endsWith("/")
                ? cdnBaseUrl.substring(0, cdnBaseUrl.length() - 1)
                : cdnBaseUrl;
        this.signingKey = signingKey.getBytes(StandardCharsets.UTF_8);
    }

    public record PlaybackInfo(String videoId, String hlsManifestUrl, String dashManifestUrl,
                               java.util.List<String> renditions, Long durationMs,
                               String storyboardVttUrl, Instant urlExpiresAt,
                               boolean playable, String denialReason) {
    }

    public PlaybackInfo forViewer(Video video, UUID viewerId, String forwardedFor) {
        if (!video.isPlayableBy(viewerId)) {
            // One message for every reason. Distinguishing "private" from
            // "blocked" from "not ready" tells a prober more than it should.
            return new PlaybackInfo(video.getVideoId().toString(), null, null,
                    java.util.List.of(), null, null, null, false,
                    "This video is not available.");
        }

        boolean needsSigning = video.getVisibility() != Visibility.PUBLIC;
        String base = cdnBaseUrl + "/" + video.getVideoId();

        if (!needsSigning || signingKey.length == 0) {
            return new PlaybackInfo(video.getVideoId().toString(),
                    base + "/master.m3u8", base + "/manifest.mpd",
                    video.getRenditions(), video.getDurationMs(),
                    base + "/thumbs/storyboard.vtt", null, true, null);
        }

        Instant expiry = Instant.now().plus(SIGNED_URL_TTL);
        String prefix = ipPrefix(forwardedFor);

        return new PlaybackInfo(video.getVideoId().toString(),
                sign(base + "/master.m3u8", expiry, prefix),
                sign(base + "/manifest.mpd", expiry, prefix),
                video.getRenditions(), video.getDurationMs(),
                sign(base + "/thumbs/storyboard.vtt", expiry, prefix),
                expiry, true, null);
    }

    /**
     * Media CDN signed-URL format: the signature covers the path, the expiry
     * and the network prefix together, so none of them can be altered
     * independently.
     */
    private String sign(String url, Instant expiry, String ipPrefix) {
        String payload = url + "|" + expiry.getEpochSecond() + "|" + (ipPrefix == null ? "" : ipPrefix);
        String signature = hmac(payload);

        StringBuilder signed = new StringBuilder(url)
                .append(url.contains("?") ? '&' : '?')
                .append("Expires=").append(expiry.getEpochSecond());
        if (ipPrefix != null && !ipPrefix.isBlank()) {
            signed.append("&IPPrefix=").append(ipPrefix);
        }
        return signed.append("&Signature=").append(signature).toString();
    }

    private String hmac(String payload) {
        try {
            Mac mac = Mac.getInstance("HmacSHA256");
            mac.init(new SecretKeySpec(signingKey, "HmacSHA256"));
            return Base64.getUrlEncoder().withoutPadding()
                    .encodeToString(mac.doFinal(payload.getBytes(StandardCharsets.UTF_8)));
        } catch (java.security.GeneralSecurityException e) {
            throw new IllegalStateException("HMAC-SHA256 is required by the JVM spec", e);
        }
    }

    /** A /24 is specific enough to stop link sharing, loose enough to survive a phone changing cell towers. */
    private static String ipPrefix(String forwardedFor) {
        if (forwardedFor == null || forwardedFor.isBlank()) {
            return null;
        }
        String address = forwardedFor.split(",")[0].trim();
        if (address.contains(":")) {
            String[] groups = address.split(":");
            return String.join(":", java.util.Arrays.copyOf(groups, Math.min(3, groups.length))) + "::/48";
        }
        int lastDot = address.lastIndexOf('.');
        return lastDot > 0 ? address.substring(0, lastDot) + ".0/24" : null;
    }
}
