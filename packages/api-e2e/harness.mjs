import { execFile, spawn } from "node:child_process";
import { randomUUID } from "node:crypto";
import { once } from "node:events";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { promisify } from "node:util";
import { createTRPCClient, httpBatchLink } from "@trpc/client";
import pg from "pg";

const exec = promisify(execFile);
const root = path.resolve(import.meta.dirname, "../..");
const target = process.env.API_TARGET || "node";
if (!["node", "go"].includes(target))
  throw Error("API_TARGET must be node or go");

async function port() {
  const socket = createServer();
  socket.listen(0, "127.0.0.1");
  await once(socket, "listening");
  const number = socket.address().port;
  await new Promise((resolve) => socket.close(resolve));
  return number;
}

export async function until(fn, timeout = 10000) {
  const end = Date.now() + timeout;
  while (Date.now() < end) {
    if (await fn()) return;
    await delay(50);
  }
  throw Error(`Timed out waiting for ${fn}`);
}

function launch(cmd, args, options) {
  const child = spawn(cmd, args, {
    stdio: ["ignore", "pipe", "pipe"],
    ...options,
  });
  let logs = "";
  const collect = (chunk) => {
    logs = (logs + chunk).slice(-20000);
  };
  child.stdout.on("data", collect);
  child.stderr.on("data", collect);
  const done = once(child, "exit");
  return {
    logs: () => logs,
    async ready(check) {
      try {
        await until(async () => {
          if (child.exitCode !== null || child.signalCode)
            throw Error("Process exited");
          return check();
        }, 45000);
      } catch (err) {
        throw Error(`${cmd} startup: ${logs}`, { cause: err });
      }
    },
    async stop() {
      if (child.exitCode === null && !child.signalCode) child.kill("SIGTERM");
      const timer = setTimeout(() => child.kill("SIGKILL"), 5000);
      try {
        await done;
      } finally {
        clearTimeout(timer);
      }
    },
  };
}

export class Fixture {
  services = new Set();
  project = "demo-bcv-e2e";
  container = `bcv-contract-${randomUUID()}`;

  async init() {
    this.dir = await mkdtemp(path.join(tmpdir(), "bcv-contract-"));
    await exec("docker", [
      "run",
      "--rm",
      "-d",
      "--name",
      this.container,
      "-p",
      "127.0.0.1::5432",
      "-e",
      "POSTGRES_PASSWORD=contract",
      "postgres:18-alpine",
    ]);
    this.hasContainer = true;
    const binding = await exec("docker", ["port", this.container, "5432/tcp"]);
    this.database = `postgresql://postgres:contract@${binding.stdout.trim()}/postgres`;
    this.db = new pg.Pool({ connectionString: this.database });
    await until(
      () =>
        this.db.query("SELECT 1").then(
          () => true,
          () => false,
        ),
      30000,
    );
    const env = { ...process.env, DATABASE_URL: this.database };
    const needsNode = target === "node" || process.env.API_INTEROP === "1";
    const commands = needsNode
      ? ["db:generate", "db:migrate:deploy", "build"]
      : ["db:migrate:deploy"];
    for (const command of commands) {
      await exec("pnpm", ["--filter", "@bcv-rates/api", command], {
        cwd: root,
        env,
      });
    }
    if (target === "go" || process.env.API_INTEROP === "1") {
      this.bin = path.join(this.dir, "bcv-api");
      await exec("go", ["build", "-o", this.bin, "."], {
        cwd: path.join(root, "apps/api-go"),
      });
    }
    this.authHost = `127.0.0.1:${await port()}`;
    await writeFile(
      path.join(this.dir, "firebase.json"),
      JSON.stringify({
        emulators: {
          auth: {
            host: "127.0.0.1",
            port: Number(this.authHost.split(":")[1]),
          },
          hub: { port: await port() },
          logging: { port: await port() },
          ui: { enabled: false },
        },
      }),
    );
    this.auth = launch(
      path.join(import.meta.dirname, "node_modules/.bin/firebase"),
      ["emulators:start", "--only", "auth", "--project", this.project],
      { cwd: this.dir },
    );
    await this.auth.ready(() =>
      fetch(`http://${this.authHost}/`).then(
        (r) => r.ok,
        () => false,
      ),
    );
    this.users = await Promise.all([this.user(), this.user()]);
  }

  async user() {
    const res = await fetch(
      "http://" +
        this.authHost +
        "/identitytoolkit.googleapis.com/v1/accounts:signUp?key=local",
      {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ returnSecureToken: true }),
      },
    );
    if (!res.ok) throw Error(await res.text());
    const user = await res.json();
    return {
      id: user.localId,
      headers: { authorization: `Bearer ${user.idToken}` },
    };
  }

  env(extra) {
    return {
      ...process.env,
      NODE_ENV: "test",
      DATABASE_URL: this.database,
      GCLOUD_PROJECT: this.project,
      FIREBASE_PROJECT_ID: this.project,
      FIREBASE_CONFIG: JSON.stringify({ projectId: this.project }),
      FIREBASE_SERVICE_ACCOUNT_JSON: "",
      FIREBASE_CLIENT_EMAIL: "",
      FIREBASE_PRIVATE_KEY: "",
      FIREBASE_AUTH_EMULATOR_HOST: this.authHost,
      BCV_INGEST_ENABLED: "false",
      BCV_ALLOW_INSECURE_TLS: "false",
      INTERNAL_API_KEY: "contract-key",
      INTERNAL_API_KEY_HEADER: "x-contract-key",
      GET_LATEST_REQUIRE_SERVER_KEY: "false",
      CUSTOM_RATES_MAX_PER_USER: "2",
      CORS_ORIGINS: "https://client.example",
      BCV_TEST_NOW: "2026-01-11T03:59:59.999Z",
      ...extra,
    };
  }

  async server(extra = {}, implementation = target) {
    const address = await port();
    const env = this.env({ ...extra, PORT: String(address) });
    const proc =
      implementation === "node"
        ? launch(process.execPath, ["apps/api/dist/src/main.js"], {
            cwd: root,
            env,
          })
        : launch(this.bin, [], { cwd: root, env });
    this.services.add(proc);
    const url = `http://127.0.0.1:${address}/api/trpc`;
    await proc.ready(() =>
      fetch(
        url +
          "/exchangeRates.getByDate?input=%7B%22date%22%3A%222026-01-01%22%7D",
      ).then(
        (r) => r.ok,
        () => false,
      ),
    );
    return {
      url,
      logs: proc.logs,
      stop: async () => {
        await proc.stop();
        this.services.delete(proc);
      },
      client(headers = {}) {
        return createTRPCClient({ links: [httpBatchLink({ url, headers })] });
      },
    };
  }

  async importCSV(file, replace = false, implementation = target) {
    const args = ["--file", file, ...(replace ? ["--replace"] : [])];
    if (implementation === "node")
      await exec(
        process.execPath,
        ["apps/api/scripts/import-historical-rates.mjs", ...args],
        { cwd: root, env: this.env({}), timeout: 30000 },
      );
    else
      await exec(this.bin, ["import-historical", ...args], {
        cwd: root,
        env: this.env({}),
        timeout: 30000,
      });
  }

  async reset() {
    await this.db.query(
      'TRUNCATE "HistoricalExchangeRate","ExchangeRate","UserCustomRate"',
    );
  }

  async close() {
    try {
      for (const proc of this.services) await proc.stop();
      await this.auth?.stop();
      await this.db?.end();
    } finally {
      if (this.hasContainer) await exec("docker", ["rm", "-f", this.container]);
      if (this.dir) await rm(this.dir, { recursive: true, force: true });
    }
  }
}
