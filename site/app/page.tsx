import { connection } from "next/server";
import { Dashboard } from "@/components/Dashboard";

export default async function Page() {
  // Render per request so proxy.ts can give every response a fresh CSP
  // nonce. The live numbers themselves load in the browser from /api/live.
  await connection();
  return <Dashboard />;
}
