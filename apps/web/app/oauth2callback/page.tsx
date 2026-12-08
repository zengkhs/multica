/**
 * Relay-facing alias of the srdcloud callback route. The vendor relay only
 * accepts loopback destinations in the vendor CLI's proven format
 * (http://127.0.0.1:<port>/oauth2callback?…), so the authorize leg embeds
 * THIS path in the base64 state; the page itself is the shared rdcloud
 * callback — query parameters (the CSRF `state`, the appended `code`) pass
 * through untouched.
 */
export { default } from "../auth/rdcloud/callback/page";