import assert from "node:assert/strict";
import path from "node:path";
import { after, before, test } from "node:test";
import { Fixture } from "./harness.mjs";

const fx = new Fixture();
let node, go;
before(async () => {
  await fx.init();
  node = await fx.server({}, "node");
  go = await fx.server({}, "go");
});
after(() => fx.close());

test("rollback: both servers read, update and delete the other's committed writes", async () => {
  for (const [writer, reader] of [
    [go, node],
    [node, go],
  ]) {
    const a = writer.client(fx.users[0].headers),
      b = reader.client(fx.users[0].headers);
    const item = await a.customRates.create.mutate({
      label: "SHARED",
      rate: "1.2345678901",
    });
    assert.deepEqual((await b.customRates.list.query()).items, [item]);
    const updated = await b.customRates.update.mutate({
      id: item.id,
      rate: "3.0000000001",
    });
    assert.deepEqual((await a.customRates.list.query()).items, [updated]);
    assert.deepEqual(await b.customRates.delete.mutate({ id: item.id }), {
      ok: true,
    });
    assert.deepEqual((await a.customRates.list.query()).items, []);
  }
});

test("Go serializes concurrent creates at the per-user quota", async () => {
  const outcomes = await Promise.allSettled(
    ["ONE", "TWO", "THREE", "FOUR"].map((label) =>
      go
        .client(fx.users[0].headers)
        .customRates.create.mutate({ label, rate: "1" }),
    ),
  );
  assert.equal(outcomes.filter((r) => r.status === "fulfilled").length, 2);
  for (const result of outcomes.filter((r) => r.status === "rejected"))
    assert.equal(result.reason.data.code, "FORBIDDEN");
  assert.equal(
    (await node.client(fx.users[0].headers).customRates.list.query()).items
      .length,
    2,
  );
});

test("Both importers reproduce every historical business row from the bundled CSV", async (t) => {
  const csv = path.resolve(
    import.meta.dirname,
    "../../apps/api/data/bcv_usd_ves_historico.csv",
  );
  async function imported(implementation) {
    await fx.reset();
    await fx.importCSV(csv, false, implementation);
    const history = await fx.db.query(
      'SELECT currency,date::text,rate::text,"fetchedAt"::text FROM "HistoricalExchangeRate" ORDER BY currency,date',
    );
    const current = await fx.db.query(
      'SELECT currency,"validAt"::text,rate::text,"fetchedAt"::text FROM "ExchangeRate" ORDER BY currency,"validAt"',
    );
    return { history: history.rows, current: current.rows };
  }
  const reference = await imported("node");
  assert.ok(reference.history.length > 0);
  assert.deepEqual(await imported("go"), reference);
  t.diagnostic(
    reference.history.length +
      " historical rows and " +
      reference.current.length +
      " current rows compared",
  );
  for (const date of ["2023-10-03", "2024-02-29", "2025-12-25"]) {
    const read = (server) =>
      server.client().exchangeRates.getByDate.query({ date });
    assert.deepEqual(await read(go), await read(node));
  }
  for (const [name, server] of [
    ["Node", node],
    ["Go", go],
  ]) {
    const timings = [];
    const client = server.client();
    for (let i = 0; i < 31; i++) {
      const start = performance.now();
      await client.exchangeRates.getByDate.query({ date: "2024-02-29" });
      if (i > 0) timings.push(performance.now() - start);
    }
    timings.sort((a, b) => a - b);
    t.diagnostic(
      name +
        " loopback getByDate (30 reads): p50 " +
        timings[14].toFixed(1) +
        " ms, p95 " +
        timings[28].toFixed(1) +
        " ms",
    );
  }
});

test("Wire errors match for invalid dates, user fields, HTTP methods and mixed procedure types", async () => {
  const cases = [
    ["exchangeRates.getByDate", "GET", { date: "2026-02-30" }],
    ["exchangeRates.getByDate", "GET", {}],
    ["exchangeRates.getByDate", "POST", {}],
    ["historicalRates.getHistory", "GET", { currency: "GBP", limit: 0 }],
    ["customRates.create", "POST", { label: "!", rate: "1" }],
    ["customRates.create", "POST", { label: "", rate: "" }],
    ["customRates.update", "POST", { id: "x" }],
    ["customRates.update", "POST", { id: 1, label: null }],
    ["account.delete,customRates.list", "POST", {}, true],
  ];
  for (const [route, method, input, batch] of cases) {
    async function response(server) {
      const url = new URL(`${server.url}/${route}`);
      const options = {
        method,
        headers: { ...fx.users[0].headers, "content-type": "application/json" },
      };
      if (batch) url.searchParams.set("batch", "1");
      if (method === "GET")
        url.searchParams.set("input", JSON.stringify(input));
      else options.body = JSON.stringify(input);
      const res = await fetch(url, options);
      const json = await res.json();
      // tRPC includes a Node stack outside production. It is diagnostic metadata.
      delete json.error.data.stack;
      return { status: res.status, body: json };
    }
    assert.deepEqual(await response(go), await response(node), route);
  }
});
