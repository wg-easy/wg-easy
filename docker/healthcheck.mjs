import { X509Certificate } from "node:crypto";
import { get as httpGet } from "node:http";
import { get as httpsGet } from "node:https";

const host = process.env.NITRO_HOST || process.env.HOST || "0.0.0.0";
const hostname =
  host === "0.0.0.0" ? "127.0.0.1" : host === "::" ? "::1" : host;
const socketPath = process.env.NITRO_UNIX_SOCKET;
const baseURL =
  process.env.NITRO_APP_BASE_URL ?? process.env.NUXT_APP_BASE_URL ?? "/";
const options = {
  ...(socketPath
    ? { socketPath }
    : { hostname, port: process.env.NITRO_PORT || process.env.PORT || 51821 }),
  path: `${baseURL.replace(/\/$/, "")}/api/health`,
  signal: AbortSignal.timeout(4000),
};

const cert = process.env.NITRO_SSL_CERT;
const tls = cert && process.env.NITRO_SSL_KEY;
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
