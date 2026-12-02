import { readFileSync } from "node:fs";
import { createServer as createHTTPServer, type RequestListener } from "node:http";
import { createServer as createHTTPSServer } from "node:https";
import { TLSSocket } from "node:tls";

export function branchAuthListener(handler: RequestListener, clientDNS: string | undefined, allowLabHTTP: boolean,
  dir = "/run/branch-relay-server") {
  if (!clientDNS) {
    if (!allowLabHTTP) throw new Error("Managed Auth requires its private relay identity");
    return createHTTPServer(handler);
  }
  if (allowLabHTTP) throw new Error("Managed Auth requires a new HTTPS credential generation");
  return createHTTPSServer({
    minVersion: "TLSv1.3", requestCert: true, rejectUnauthorized: true,
    ca: readFileSync(dir + "/client-ca.crt"), cert: readFileSync(dir + "/tls.crt"), key: readFileSync(dir + "/tls.key"),
  }, (request, response) => {
    const socket = request.socket;
    if (!(socket instanceof TLSSocket) || !socket.authorized ||
        socket.getPeerCertificate().subjectaltname !== "DNS:" + clientDNS) {
      response.writeHead(403).end();
      return;
    }
    handler(request, response);
  });
}
