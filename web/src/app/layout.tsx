import type { Metadata, Viewport } from 'next';
import { Suspense } from 'react';

import { SiteHeader } from '@/components/site-header';

import { Providers } from './providers';
import './globals.css';

export const metadata: Metadata = {
  title: { default: 'Video Platform', template: '%s · Video Platform' },
  description: 'Watch, upload, and share video.',
  // Absolute URLs for social cards; relative ones break when a crawler
  // resolves them against its own origin.
  metadataBase: new URL(process.env.NEXT_PUBLIC_SITE_URL ?? 'https://video-platform.app'),
};

export const viewport: Viewport = {
  themeColor: [
    { media: '(prefers-color-scheme: light)', color: '#ffffff' },
    { media: '(prefers-color-scheme: dark)', color: '#0a0a0a' },
  ],
  width: 'device-width',
  initialScale: 1,
};

export default function RootLayout({ children }: { children: React.ReactNode }) {
  return (
    <html lang="en" suppressHydrationWarning>
      <body className="min-h-dvh bg-background text-foreground antialiased">
        <Providers>
          {/* Skip link first in the DOM so keyboard users can jump past the
              navigation without tabbing through every sidebar item. */}
          <a
            href="#main"
            className="sr-only focus:not-sr-only focus:fixed focus:left-4 focus:top-4 focus:z-50 focus:rounded-md focus:bg-primary focus:px-4 focus:py-2 focus:text-primary-foreground"
          >
            Skip to content
          </a>
          {/* The header reads the query string, which suspends during
              prerender, so it needs its own boundary — otherwise every page
              that renders it is pushed to client-side rendering. */}
          <Suspense fallback={<div className="h-[57px] border-b border-border" />}>
            <SiteHeader />
          </Suspense>
          <main id="main">{children}</main>
        </Providers>
      </body>
    </html>
  );
}
