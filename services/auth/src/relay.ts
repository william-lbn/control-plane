import { X509Certificate, createPrivateKey } from "node:crypto";
import { readFileSync, readlinkSync } from "node:fs";
import { createServer as createHTTPServer, type RequestListener } from "node:http";
import { createServer as createHTTPSServer } from "node:https";
import { TLSSocket } from "node:tls";

export function branchAuthListener(handler: RequestListener, clientDNS: string | undefined, allowLabHTTP: boolean,
  dir = "/run/branch-relay-server", serverDNS?: string) {
  if (!clientDNS) {
    if (!allowLabHTTP) throw new Error("Managed Auth requires its private relay identity");
    return createHTTPServer(handler);
  }
  if (allowLabHTTP) throw new Error("Managed Auth requires a new HTTPS credential generation");
  const trustedClients = readFileSync(dir + "/client-ca.crt");
  const siteIssuer = serverDNS ? new X509Certificate(readFileSync(dir + "/server-ca.crt")) : undefined;
  function snapshot() {
    const generation = readlinkSync(dir + "/..data");
    if (generation === "." || generation === ".." || generation.includes("/")) throw new Error("Invalid relay Secret projection");
    return generation;
  }
  function credentials(generation?: string) {
    const folder = generation ? dir + "/" + generation : dir;
    const cert = readFileSync(folder + "/tls.crt"), key = readFileSync(folder + "/tls.key");
    if (siteIssuer) {
      const leaf = new X509Certificate(cert);
      const now = Date.now();
      if (leaf.subjectAltName !== "DNS:" + serverDNS || leaf.ca ||
          !leaf.keyUsage?.includes("1.3.6.1.5.5.7.3.1") ||
          now < Date.parse(leaf.validFrom) || now >= Date.parse(leaf.validTo) ||
          !leaf.checkIssued(siteIssuer) || !leaf.verify(siteIssuer.publicKey) ||
          !leaf.checkPrivateKey(createPrivateKey(key)))
        throw new Error("Untrusted branch relay certificate generation");
    }
    return { cert, key, ca: trustedClients, minVersion: "TLSv1.3" as const };
  }
  let loaded = siteIssuer ? snapshot() : undefined;
  const server = createHTTPSServer({
    requestCert: true, rejectUnauthorized: true,
    ...credentials(loaded),
  }, (request, response) => {
    const socket = request.socket;
    if (!(socket instanceof TLSSocket) || !socket.authorized ||
        socket.getPeerCertificate().subjectaltname !== "DNS:" + clientDNS) {
      response.writeHead(403).end();
      return;
    }
    handler(request, response);
  });
  if (siteIssuer) {
    let rejected = "";
    const renewal = setInterval(() => {
      try {
        const current = snapshot();
        if (current === loaded || current === rejected) return;
        try {
          server.setSecureContext(credentials(current));
          loaded = current;
          rejected = "";
        } catch {
          rejected = current;
        }
      } catch {
        // Retain the last verified context when kubelet has no new projection.
      }
    }, 1000);
    renewal.unref();
    server.once("close", () => clearInterval(renewal));
  }
  return server;
}
