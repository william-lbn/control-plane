import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import https from "node:https";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { setTimeout as delay } from "node:timers/promises";
import { TLSSocket } from "node:tls";
import { branchAuthListener } from "../src/relay.ts";

test("branch Auth checks relay CA and exact client identity before its handler", async () => {
  const dir=mkdtempSync(join(tmpdir(),"auth-relay-"));
  const openssl=(args:string[])=>execFileSync("openssl",args,{cwd:dir,stdio:"ignore"});
  try {
    openssl(["req","-x509","-newkey","ec","-pkeyopt","ec_paramgen_curve:P-256","-nodes","-days","1","-subj","/CN=unit-ca","-keyout","ca.key","-out","client-ca.crt"]);
    for (const [name,dns,usage] of [["server","branch.test","serverAuth"],["api","api.test","clientAuth"],["other","api.other","clientAuth"]]) {
      openssl(["req","-new","-newkey","ec","-pkeyopt","ec_paramgen_curve:P-256","-nodes","-subj","/CN="+dns,"-keyout",name+".key","-out",name+".csr"]);
      writeFileSync(join(dir,name+".ext"),"subjectAltName=DNS:"+dns+"\nextendedKeyUsage="+usage+"\n");
      openssl(["x509","-req","-in",name+".csr","-CA","client-ca.crt","-CAkey","ca.key","-CAcreateserial","-days","1","-extfile",name+".ext","-out",name+".crt"]);
    }
    const read=(name:string)=>readFileSync(join(dir,name));
    writeFileSync(join(dir,"tls.crt"),read("server.crt"));writeFileSync(join(dir,"tls.key"),read("server.key"));
    let calls=0;
    const server=branchAuthListener((_req,res)=>{calls++;res.writeHead(204).end();},"api.test",false,dir);
    server.listen(0,"127.0.0.1");await once(server,"listening");
    try {
      const address=server.address();assert(address && typeof address!=="string");
      const query=(name?:string)=>new Promise<number|undefined>((resolve,reject)=>{
        https.get({hostname:"127.0.0.1",port:address.port,servername:"branch.test",agent:false,ca:read("client-ca.crt"),
          ...(name?{cert:read(name+".crt"),key:read(name+".key")}:{})},resp=>{resp.resume();resolve(resp.statusCode);}).on("error",reject);
      });
      assert.equal(await query("api"),204);
      assert.equal(await query("other"),403);
      await assert.rejects(query());
      assert.equal(calls,1);
    } finally {server.close();await once(server,"close");}
    assert.throws(()=>branchAuthListener(()=>{},undefined,false,dir));
    assert.throws(()=>branchAuthListener(()=>{},"api.test",true,dir));
  } finally {rmSync(dir,{recursive:true,force:true});}
});

test("branch Auth renews only an independently trusted certificate for its original Service", async () => {
  const dir = mkdtempSync(join(tmpdir(), "auth-relay-renewal-"));
  const openssl = (args: string[]) => execFileSync("openssl", args, { cwd: dir, stdio: "ignore" });
  const read = (name: string) => readFileSync(join(dir, name));
  try {
    for (const name of ["server", "client"]) {
      openssl(["req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-days", "1",
        "-subj", "/CN=" + name, "-keyout", name + "-ca.key", "-out", name + "-ca.crt"]);
    }
    for (const [version, dns, issuer] of [["old", "branch.test", "server"], ["wrong", "other.test", "server"],
      ["new", "branch.test", "server"], ["api", "api.test", "client"]]) {
      mkdirSync(join(dir, version));
      openssl(["req", "-new", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-subj", "/CN=" + dns,
        "-keyout", version + "/tls.key", "-out", version + "/leaf.csr"]);
      writeFileSync(join(dir, version, "leaf.ext"), "subjectAltName=DNS:" + dns + "\nextendedKeyUsage=" + issuer + "Auth\n");
      openssl(["x509", "-req", "-in", version + "/leaf.csr", "-CA", issuer + "-ca.crt", "-CAkey", issuer + "-ca.key",
        "-CAcreateserial", "-days", "1", "-extfile", version + "/leaf.ext", "-out", version + "/tls.crt"]);
    }
    function rotate(generation: string) {
      symlinkSync(generation, join(dir, ".next"));
      renameSync(join(dir, ".next"), join(dir, "..data"));
    }
    rotate("old");
    const server = branchAuthListener((_request, response) => response.writeHead(204).end(), "api.test", false, dir, "branch.test");
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
    try {
      const address = server.address();
      assert(address && typeof address !== "string");
      const certificate = () => new Promise<string | undefined>((resolve, reject) => {
        https.get({ hostname: "127.0.0.1", port: address.port, servername: "branch.test", agent: false,
          ca: read("server-ca.crt"), cert: read("api/tls.crt"), key: read("api/tls.key") }, response => {
          assert.equal(response.statusCode, 204);
          assert(response.socket instanceof TLSSocket);
          resolve(response.socket.getPeerCertificate().fingerprint256);
          response.resume();
        }).on("error", reject);
      });
      const before = await certificate();
      assert(before);
      rotate("wrong");
      await delay(1200);
      assert.equal(await certificate(), before);
      rotate("new");
      await delay(1200);
      assert.notEqual(await certificate(), before);
    } finally { server.close(); await once(server, "close"); }
  } finally { rmSync(dir, { recursive: true, force: true }); }
});
