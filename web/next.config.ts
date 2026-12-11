import type { NextConfig } from 'next';

const config: NextConfig = {
  reactStrictMode: true,

  // Produces a minimal server bundle for the container image instead of
  // shipping the whole node_modules tree.
  output: 'standalone',

  images: {
    remotePatterns: [
      { protocol: 'https', hostname: 'cdn.video-platform.app' },
      { protocol: 'https', hostname: 'storage.googleapis.com' },
      // The local MinIO/fake-GCS stand-in.
      { protocol: 'http', hostname: 'localhost', port: '9000' },
    ],
    // Thumbnails are the bulk of image traffic and they are all 16:9.
    deviceSizes: [320, 480, 640, 828, 1080, 1280, 1920],
  },

  async headers() {
    return [
      {
        source: '/:path*',
        headers: [
          { key: 'X-Content-Type-Options', value: 'nosniff' },
          { key: 'Referrer-Policy', value: 'strict-origin-when-cross-origin' },
          // The player needs frame-ancestors for embeds; everything else is
          // locked down. blob: is required by hls.js, which creates object URLs
          // for the media source.
          {
            key: 'Content-Security-Policy',
            value: [
              "default-src 'self'",
              "script-src 'self' 'unsafe-inline'",
              "style-src 'self' 'unsafe-inline'",
              "img-src 'self' https://cdn.video-platform.app https://storage.googleapis.com data: blob:",
              "media-src 'self' https://cdn.video-platform.app blob:",
              "connect-src 'self' https://api.video-platform.app https://cdn.video-platform.app wss://api.video-platform.app",
              "frame-ancestors 'none'",
              "base-uri 'self'",
              "form-action 'self'",
            ].join('; '),
          },
        ],
      },
    ];
  },
};

export default config;
