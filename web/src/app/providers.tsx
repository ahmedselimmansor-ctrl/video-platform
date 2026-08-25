'use client';

import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { useState, type ReactNode } from 'react';

import { ApiError } from '@/lib/api/client';

export function Providers({ children }: { children: ReactNode }) {
  // Created in state, not at module scope: a module-level client is shared
  // across requests during SSR, which leaks one user's cached data into
  // another user's render.
  const [queryClient] = useState(
    () =>
      new QueryClient({
        defaultOptions: {
          queries: {
            staleTime: 30_000,
            gcTime: 5 * 60_000,
            // Refetching on every tab focus is a surprising amount of traffic
            // for very little benefit on a video site.
            refetchOnWindowFocus: false,
            retry: (failureCount, error) => {
              // A 404 or a 403 will not become a 200 on retry; retrying just
              // delays the error the user needs to see.
              if (error instanceof ApiError && !error.isRetryable) {
                return false;
              }
              return failureCount < 3;
            },
            retryDelay: (attempt) =>
              // Full jitter, matching the server-side policy: without it every
              // open tab retries in lockstep the moment a service recovers.
              Math.min(30_000, 1000 * 2 ** attempt) * (0.5 + Math.random() * 0.5),
          },
          mutations: {
            retry: false,
          },
        },
      }),
  );

  return <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>;
}
