import { get } from "node:http";

const host = process.env.NITRO_HOST || process.env.HOST || "0.0.0.0";
const hostname =
  host === "0.0.0.0" ? "127.0.0.1" : host === "::" ? "::1" : host;
get(
  {
    hostname,
    port: process.env.NITRO_PORT || process.env.PORT || 51821,
    path: "/api/health",
    signal: AbortSignal.timeout(4000),
  },
  (response) => process.exit(response.statusCode === 204 ? 0 : 1),
).on("error", () => process.exit(1));
