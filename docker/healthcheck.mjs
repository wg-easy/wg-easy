import { get } from "node:http";

const host = process.env.NITRO_HOST || process.env.HOST;
const hostname =
  host === "::" ? "::1" : !host || host === "0.0.0.0" ? "127.0.0.1" : host;
const base =
  process.env.NITRO_APP_BASE_URL ?? process.env.NUXT_APP_BASE_URL ?? "/";
const port = Number(process.env.NITRO_PORT || process.env.PORT || 51821);
const socketPath = process.env.NITRO_UNIX_SOCKET;
if (!socketPath && !port) process.exit(1);

get(
  {
    hostname,
    port,
    socketPath,
    path: `${base.replace(/\/$/, "")}/api/health`,
    signal: AbortSignal.timeout(4000),
  },
  (response) => process.exit(response.statusCode === 204 ? 0 : 1),
).on("error", () => process.exit(1));
