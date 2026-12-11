'use client';

import Link from 'next/link';
import { useRouter, useSearchParams } from 'next/navigation';
import { useEffect, useState } from 'react';

export function SiteHeader() {
  const router = useRouter();
  const params = useSearchParams();
  const [query, setQuery] = useState(params.get('q') ?? '');

  // Keeps the box in step when the URL changes underneath it — arriving from a
  // shared link, or pressing back after a search. Without this the input keeps
  // whatever was last typed while the results below it show something else.
  useEffect(() => {
    setQuery(params.get('q') ?? '');
  }, [params]);

  return (
    <header className="sticky top-0 z-40 border-b border-border bg-background/95 backdrop-blur">
      <div className="mx-auto flex w-full max-w-[1600px] items-center gap-4 px-4 py-3">
        <Link href="/" className="shrink-0 text-lg font-semibold tracking-tight">
          Video Platform
        </Link>

        <form
          role="search"
          className="flex min-w-0 flex-1 justify-center"
          onSubmit={(event) => {
            event.preventDefault();
            const trimmed = query.trim();
            if (!trimmed) return;
            // Navigating rather than fetching in place keeps the query in the
            // URL, so a search is shareable and the back button behaves.
            router.push(`/search?q=${encodeURIComponent(trimmed)}`);
          }}
        >
          <label htmlFor="site-search" className="sr-only">
            Search videos
          </label>
          <input
            id="site-search"
            type="search"
            value={query}
            onChange={(event) => setQuery(event.target.value)}
            placeholder="Search"
            // enterKeyHint changes the on-screen keyboard's return key to
            // "search" on touch keyboards, which is most of the traffic.
            enterKeyHint="search"
            className="w-full max-w-xl rounded-full border border-border bg-muted px-4 py-2 text-sm outline-none focus-visible:border-ring focus-visible:ring-2 focus-visible:ring-ring"
          />
        </form>

        <Link
          href="/upload"
          className="shrink-0 rounded-full border border-border px-4 py-2 text-sm font-medium hover:bg-muted"
        >
          Upload
        </Link>
      </div>
    </header>
  );
}
