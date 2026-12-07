import { X509Certificate } from "node:crypto";
import { readFileSync, statSync } from "node:fs";
import { get as httpGet } from "node:http";
import { get as httpsGet } from "node:https";

// The Nuxt dev server can bind a different port or terminate HTTPS. Nitro
// publishes its local HTTP worker address after the API is ready to serve.
function devWorker() {
  const lock = JSON.parse(readFileSync(".nuxt/nuxt.lock", "utf8"));
  const { dev } = JSON.parse(readFileSync(".nuxt/nitro.json", "utf8"));
  if (
    lock.command !== "dev" ||
    !lock.url ||
    !Number.isInteger(dev?.pid) ||
    dev.pid <= 0 ||
    dev.pid !== lock.pid
  ) {
    process.exit(1);
  }
  try {
    process.kill(dev.pid, 0);
  } catch (error) {
    if (error.code !== "EPERM") throw error;
  }
  const { socketPath, host, port } = dev.workerAddress;
  if (typeof socketPath === "string" && socketPath) {
    return { address: { socketPath }, baseURL: lock.baseURL };
  }
  // NITRO_NO_UNIX_SOCKET makes Nitro bind an ephemeral loopback port.
  if (
    host !== "127.0.0.1" ||
    !Number.isInteger(port) ||
    port < 1 ||
    port > 65535
  ) {
    process.exit(1);
  }
  return { address: { hostname: host, port }, baseURL: lock.baseURL };
}

const dev = process.argv[2] === "--dev" ? devWorker() : undefined;
const host = process.env.NITRO_HOST || process.env.HOST || "0.0.0.0";
const hostname =
  host === "0.0.0.0" ? "127.0.0.1" : host === "::" ? "::1" : host;
let port = process.env.NITRO_PORT || process.env.PORT || 51821;
const socketPath = process.env.NITRO_UNIX_SOCKET;
if (!dev && !socketPath && Number(port) === 0) {
  const file = "/etc/wireguard/.wg-easy-health-port";
  const record = JSON.parse(readFileSync(file, "utf8"));
  if (
    !Number.isInteger(record.pid) ||
    record.pid <= 0 ||
    !Number.isInteger(record.fd) ||
    record.fd < 0 ||
    !Number.isInteger(record.port) ||
    record.port < 1 ||
    record.port > 65535
  ) {
    process.exit(1);
  }
  const published = statSync(file);
  const held = statSync(`/proc/${record.pid}/fd/${record.fd}`);
  if (published.dev !== held.dev || published.ino !== held.ino) process.exit(1);
  port = record.port;
}
const baseURL =
  process.env.NITRO_APP_BASE_URL ??
  dev?.baseURL ??
  process.env.NUXT_APP_BASE_URL ??
  "/";
const options = {
  ...(dev?.address ?? (socketPath ? { socketPath } : { hostname, port })),
  path: `${baseURL.replace(/\/$/, "")}/api/health`,
  signal: AbortSignal.timeout(4000),
};

const cert = process.env.NITRO_SSL_CERT;
const tls = !dev && cert && process.env.NITRO_SSL_KEY;
if (tls) {
  // The local listener can present a certificate issued for its public hostname.
  const expected = new X509Certificate(cert);
  options.ca = expected.toString();
  options.allowPartialTrustChain = true;
  options.rejectUnauthorized = true;
  options.checkServerIdentity = (_hostname, peer) => {
    if (!expected.raw.equals(peer.raw)) {
      return new Error("Unexpected healthcheck server certificate");
    }
  };
}

const get = tls ? httpsGet : httpGet;
get(options, (response) =>
  process.exit(response.statusCode === 204 ? 0 : 1),
).on("error", () => process.exit(1));
