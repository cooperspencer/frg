// Takes the screenshots of the web UI with a headless Chrome:
//
//   node web.mjs CHROME PROFILE_DIR SIGN_IN_LINK OUT_DIR file:scheme:/path...
//
// record.sh runs it. It talks to Chrome directly (the WebSocket of Node 22 or
// newer), because a screenshot of a signed-in page needs the sign-in first.
import { spawn } from "node:child_process";
import { writeFileSync } from "node:fs";
import { join } from "node:path";

const [chrome, profile, link, out, ...shots] = process.argv.slice(2);
const proc = spawn(chrome, ["--headless=new", "--disable-gpu", "--hide-scrollbars", "--no-first-run", "--remote-debugging-port=0",
  `--user-data-dir=${profile}`, "about:blank"], { stdio: ["ignore", "ignore", "pipe"] });
const late = setTimeout(() => { console.error("Chrome took too long"); proc.kill(); process.exit(1); }, 60_000);

const address = await new Promise((resolve, reject) => {
  let log = "";
  proc.stderr.on("data", (d) => { log += d; const m = log.match(/ws:\/\/\S+/); if (m) resolve(m[0]); });
  proc.on("exit", () => reject(new Error("Chrome didn't start:\n" + log)));
});
const pages = await (await fetch(`http://${new URL(address).host}/json/list`)).json();
const ws = new WebSocket(pages.find((p) => p.type === "page").webSocketDebuggerUrl);
await new Promise((resolve, reject) => { ws.onopen = resolve; ws.onerror = () => reject(new Error("no connection to Chrome")); });

let id = 0;
const waiting = new Map(), events = new Map();
ws.onmessage = ({ data }) => {
  const m = JSON.parse(data);
  if (m.id) {
    const { resolve, reject } = waiting.get(m.id);
    waiting.delete(m.id);
    m.error ? reject(new Error(m.error.message)) : resolve(m.result);
  } else {
    events.get(m.method)?.();
    events.delete(m.method);
  }
};
const send = (method, params = {}) => new Promise((resolve, reject) => {
  waiting.set(++id, { resolve, reject });
  ws.send(JSON.stringify({ id, method, params }));
});
const loaded = () => new Promise((resolve) => events.set("Page.loadEventFired", resolve));
const js = (expression) => send("Runtime.evaluate", { expression, returnByValue: true }).then((r) => r.result.value);

await send("Page.enable");
await send("Emulation.setDeviceMetricsOverride", { width: 1280, height: 800, deviceScaleFactor: 1.5, mobile: false });
let done = loaded();
await send("Page.navigate", { url: link });
await done;
done = loaded();
await js(`document.querySelector('form input[name="code"]').form.submit()`);
await done;
if ((await js("location.pathname")) === "/-/login") throw new Error("signing in failed");

for (const shot of shots) {
  const [file, scheme, path] = shot.split(":");
  await send("Emulation.setEmulatedMedia", { features: [{ name: "prefers-color-scheme", value: scheme }] });
  done = loaded();
  await send("Page.navigate", { url: new URL(path, link).href });
  await done;
  if (await js(`!!document.querySelector("p.alert")`)) throw new Error(`${path} shows an error`);
  await new Promise((resolve) => setTimeout(resolve, 500)); // live parts
  const { data } = await send("Page.captureScreenshot", { format: "png" });
  writeFileSync(join(out, file), Buffer.from(data, "base64"));
  console.log("  " + file);
}
clearTimeout(late);
proc.removeAllListeners("exit");
proc.kill();
ws.close();
