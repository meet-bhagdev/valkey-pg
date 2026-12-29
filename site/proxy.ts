import { NextResponse, type NextRequest } from "next/server";

// Sets a nonce-based Content-Security-Policy on every page response.
// Next.js reads the nonce from the request's CSP header while rendering and
// puts it on its own scripts and styles, so no 'unsafe-inline' is needed.
// This needs the page to render per request (see app/page.tsx).
export function proxy(request: NextRequest) {
  const nonce = btoa(crypto.randomUUID());
  const dev = process.env.NODE_ENV === "development";
  const csp = [
    "default-src 'self'",
    // 'unsafe-eval' only in `next dev`, where React uses eval for error stacks.
    `script-src 'self' 'nonce-${nonce}' 'strict-dynamic'${dev ? " 'unsafe-eval'" : ""}`,
    // `next dev` injects styles without a nonce; the built app does not.
    `style-src 'self' ${dev ? "'unsafe-inline'" : `'nonce-${nonce}'`}`,
    "img-src 'self' data:",
    "font-src 'self'",
    "connect-src 'self'",
    "object-src 'none'",
    "base-uri 'self'",
    "form-action 'none'",
    "frame-ancestors 'none'",
  ].join("; ");

  const requestHeaders = new Headers(request.headers);
  requestHeaders.set("x-nonce", nonce);
  requestHeaders.set("Content-Security-Policy", csp);
  const response = NextResponse.next({ request: { headers: requestHeaders } });
  response.headers.set("Content-Security-Policy", csp);
  return response;
}

export const config = {
  // Pages only: not the JSON API (its policy is in next.config.ts) or
  // hashed static assets.
  matcher: "/((?!api/|_next/static/|_next/image/).*)",
};
