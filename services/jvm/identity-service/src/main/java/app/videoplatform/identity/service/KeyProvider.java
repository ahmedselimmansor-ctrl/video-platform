package app.videoplatform.identity.service;

import app.videoplatform.identity.config.TokenProperties;
import java.security.KeyFactory;
import java.security.KeyPair;
import java.security.KeyPairGenerator;
import java.security.NoSuchAlgorithmException;
import java.security.PrivateKey;
import java.security.PublicKey;
import java.security.spec.InvalidKeySpecException;
import java.security.spec.PKCS8EncodedKeySpec;
import java.security.spec.X509EncodedKeySpec;
import java.util.Base64;
import java.util.Map;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.core.env.Environment;
import org.springframework.stereotype.Component;

/**
 * Supplies the RSA key pair that signs access tokens.
 *
 * <p>In every deployed environment the PEMs come from Secret Manager via
 * Workload Identity — no key file exists in the image or the repository. In
 * local development, where no secret is configured, an ephemeral pair is
 * generated at startup: tokens then die with the process, which is exactly what
 * you want on a laptop and is refused outright in production.
 */
@Component
public class KeyProvider {

    private static final Logger log = LoggerFactory.getLogger(KeyProvider.class);

    private final PrivateKey privateKey;
    private final PublicKey publicKey;
    private final String keyId;

    public KeyProvider(TokenProperties properties, Environment environment) {
        this.keyId = properties.keyId();

        boolean configured = isPresent(properties.privateKeyPem()) && isPresent(properties.publicKeyPem());
        if (configured) {
            this.privateKey = parsePrivateKey(properties.privateKeyPem());
            this.publicKey = parsePublicKey(properties.publicKeyPem());
            return;
        }

        if (environment.matchesProfiles("prod")) {
            throw new IllegalStateException(
                    "videoplatform.token.private-key-pem and public-key-pem are required in production; "
                            + "they are provided by Secret Manager, never checked in");
        }

        log.warn("No signing key configured — generating an ephemeral RSA key pair. "
                + "Tokens will not survive a restart. Development only.");
        KeyPair pair = generate();
        this.privateKey = pair.getPrivate();
        this.publicKey = pair.getPublic();
    }

    public PrivateKey privateKey() {
        return privateKey;
    }

    public PublicKey publicKey() {
        return publicKey;
    }

    public String keyId() {
        return keyId;
    }

    /**
     * The public half in JWKS form, served at /.well-known/jwks.json so the
     * gateway can verify tokens locally instead of calling us per request.
     */
    public Map<String, Object> asJwks() {
        java.security.interfaces.RSAPublicKey rsa = (java.security.interfaces.RSAPublicKey) publicKey;
        Base64.Encoder encoder = Base64.getUrlEncoder().withoutPadding();
        return Map.of("keys", java.util.List.of(Map.of(
                "kty", "RSA",
                "use", "sig",
                "alg", "RS256",
                "kid", keyId,
                "n", encoder.encodeToString(toUnsignedBytes(rsa.getModulus())),
                "e", encoder.encodeToString(toUnsignedBytes(rsa.getPublicExponent())))));
    }

    private static boolean isPresent(String pem) {
        return pem != null && !pem.isBlank();
    }

    private static PrivateKey parsePrivateKey(String pem) {
        try {
            return KeyFactory.getInstance("RSA")
                    .generatePrivate(new PKCS8EncodedKeySpec(decodePem(pem)));
        } catch (NoSuchAlgorithmException | InvalidKeySpecException e) {
            throw new IllegalStateException("could not parse the RSA private key", e);
        }
    }

    private static PublicKey parsePublicKey(String pem) {
        try {
            return KeyFactory.getInstance("RSA")
                    .generatePublic(new X509EncodedKeySpec(decodePem(pem)));
        } catch (NoSuchAlgorithmException | InvalidKeySpecException e) {
            throw new IllegalStateException("could not parse the RSA public key", e);
        }
    }

    private static byte[] decodePem(String pem) {
        String body = pem.replaceAll("-----BEGIN [A-Z ]+-----", "")
                .replaceAll("-----END [A-Z ]+-----", "")
                .replaceAll("\\s", "");
        return Base64.getDecoder().decode(body);
    }

    private static KeyPair generate() {
        try {
            KeyPairGenerator generator = KeyPairGenerator.getInstance("RSA");
            generator.initialize(2048);
            return generator.generateKeyPair();
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException("RSA is required by the JVM spec", e);
        }
    }

    /** JWKS wants the raw magnitude, so a BigInteger's sign byte must go. */
    private static byte[] toUnsignedBytes(java.math.BigInteger value) {
        byte[] bytes = value.toByteArray();
        if (bytes.length > 1 && bytes[0] == 0) {
            byte[] trimmed = new byte[bytes.length - 1];
            System.arraycopy(bytes, 1, trimmed, 0, trimmed.length);
            return trimmed;
        }
        return bytes;
    }
}
