// Server only. Reads live/live.json from the bucket the Amplify Gen 3 S3
// integration injects as BUCKET_NAME / BUCKET_REGION. Credentials come from
// the environment's role through the SDK's default provider chain.

import { GetObjectCommand, S3Client } from "@aws-sdk/client-s3";
import { isLiveFeed } from "./feed";

const KEY = "live/live.json";
/** The feed is ~40 KB; refuse anything far larger than that. */
const MAX_BYTES = 1024 * 1024;
/** Serve the same body for this long so bursts of requests make one S3 call. */
const MEMO_MS = 1000;

export class FeedUnavailable extends Error {}

let client: S3Client | null = null;
let memo: { at: number; body: string } | null = null;
let failedAt = 0;
let inflight: Promise<string> | null = null;

function s3(): S3Client {
  client ??= new S3Client({
    region: process.env.BUCKET_REGION,
    maxAttempts: 2,
    requestHandler: { connectionTimeout: 1000, requestTimeout: 2000 },
  });
  return client;
}

async function fetchFromS3(bucket: string): Promise<string> {
  const out = await s3().send(new GetObjectCommand({ Bucket: bucket, Key: KEY }), {
    abortSignal: AbortSignal.timeout(4000),
  });
  if (!out.Body || (out.ContentLength ?? 0) > MAX_BYTES) throw new FeedUnavailable("bad object");
  const text = await out.Body.transformToString("utf-8");
  if (text.length > MAX_BYTES) throw new FeedUnavailable("bad object");
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch {
    throw new FeedUnavailable("bad json");
  }
  if (!isLiveFeed(parsed)) throw new FeedUnavailable("bad shape");
  // Returned unchanged, as the publisher wrote it.
  return text;
}

/** The feed JSON text, from a 1 s in-memory cache or from S3. */
export async function readFeed(): Promise<string> {
  const bucket = process.env.BUCKET_NAME;
  if (!bucket || !process.env.BUCKET_REGION) throw new FeedUnavailable("not configured");
  const now = Date.now();
  if (memo && now - memo.at < MEMO_MS) return memo.body;
  // A failure is remembered for the same 1 s, so an outage is not amplified.
  if (now - failedAt < MEMO_MS) throw new FeedUnavailable("recent failure");
  // Coalesce concurrent misses into one S3 request.
  inflight ??= fetchFromS3(bucket)
    .then((body) => {
      memo = { at: Date.now(), body };
      return body;
    })
    .catch((err: unknown) => {
      failedAt = Date.now();
      throw err;
    })
    .finally(() => {
      inflight = null;
    });
  return inflight;
}
