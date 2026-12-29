// GET /api/live returns the live feed (see FEED.md). It takes no input.
//
// Production reads live/live.json from S3. The response is public, the same
// for every visitor and sets no cookies, so the Amplify edge can hold it for
// 2 s (s-maxage) and serve a slightly older copy while it refreshes
// (stale-while-revalidate). Browsers keep it for 1 s. The handler also keeps
// a 1 s in-memory copy so bursts that reach the compute make one S3 call.

import { FeedUnavailable, readFeed } from "@/lib/s3feed";

export const dynamic = "force-dynamic";

const CACHE_OK = "public, max-age=1, s-maxage=2, stale-while-revalidate=5";

function jsonResponse(body: string, status: number, cacheControl: string): Response {
  return new Response(body, {
    status,
    headers: {
      "Content-Type": "application/json; charset=utf-8",
      "Cache-Control": cacheControl,
    },
  });
}

const unavailable = () =>
  jsonResponse(JSON.stringify({ error: "live feed unavailable" }), 503, "no-store");

export async function GET(): Promise<Response> {
  // Local development only. NODE_ENV is fixed to "production" by `next build`,
  // so this branch is compiled out of the deployed app.
  if (process.env.NODE_ENV !== "production" && process.env.DEMO_MOCK === "1") {
    const { mockFeed } = await import("@/lib/mock");
    const lagS = Number(process.env.DEMO_MOCK_LAG_S ?? "0");
    const now = Date.now() - (Number.isFinite(lagS) ? lagS : 0) * 1000;
    return jsonResponse(JSON.stringify(mockFeed(now, process.env.DEMO_MOCK_LEGACY === "1")), 200, CACHE_OK);
  }

  try {
    return jsonResponse(await readFeed(), 200, CACHE_OK);
  } catch (err) {
    // Log the kind of failure only; never the bucket name or a stack trace.
    const kind = err instanceof FeedUnavailable ? err.message : err instanceof Error ? err.name : "unknown";
    console.error(`live feed unavailable: ${kind}`);
    return unavailable();
  }
}
