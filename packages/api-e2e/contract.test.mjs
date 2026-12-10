import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { readFile, writeFile } from "node:fs/promises";
import http from "node:http";
import https from "node:https";
import path from "node:path";
import { after, before, beforeEach, test } from "node:test";
import { Fixture, until } from "./harness.mjs";

const fx = new Fixture();
let api;
const trusted = { "x-contract-key": "contract-key" };
const empty = { USD: null, EUR: null };
before(async () => {
  await fx.init();
  api = await fx.server();
});
beforeEach(() => fx.reset());
after(() => fx.close());
const iso = (day) => `2026-01-${day}T00:00:00.000Z`;
const observed = iso("08");
function snapshot(day, rate) {
  return { rate, validAt: iso(day), fetchedAt: observed };
}
async function seed() {
  await fx.db.query(
    'INSERT INTO "HistoricalExchangeRate" (id,currency,date,rate,"fetchedAt") VALUES ($1,$2,$3,$4,$5),($6,$2,$7,$8,$5),($9,$2,$10,$11,$5)',
    [
      "old",
      "USD",
      iso("08"),
      "12.3456789012",
      observed,
      "current",
      iso("10"),
      "13.2",
      "future",
      iso("12"),
      "14",
    ],
  );
  await fx.db.query(
    'INSERT INTO "ExchangeRate" (id,currency,"validAt",rate,"fetchedAt") SELECT id,currency,date,rate,"fetchedAt" FROM "HistoricalExchangeRate"',
  );
}
function fails(code, message) {
  return (err) => {
    assert.equal(err.data?.code, code, err.message);
    if (message) assert.equal(err.message, message);
    return true;
  };
}

test("dates: empty, gaps, precision, previous and future publications", async () => {
  const byDate = (date) => api.client().exchangeRates.getByDate.query({ date });
  assert.deepEqual(await byDate("2026-01-10"), empty);
  await seed();
  assert.deepEqual(await byDate("2026-01-07"), empty);
  assert.deepEqual(await byDate("2026-01-11"), {
    USD: {
      ...snapshot("10", "13.2"),
      previousRate: "12.3456789012",
      nextPublished: snapshot("12", "14"),
    },
    EUR: null,
  });
  assert.deepEqual((await byDate("2026-01-31")).USD, {
    ...snapshot("12", "14"),
    previousRate: "13.2",
    nextPublished: null,
  });
  await assert.rejects(byDate("2026-02-30"), fails("BAD_REQUEST"));
});

test("transport: real client batching, raw mixed response, methods and CORS", async () => {
  const client = api.client();
  const [ok, invalid] = await Promise.allSettled([
    client.exchangeRates.getByDate.query({ date: "2026-01-10" }),
    client.exchangeRates.getByDate.query({ date: "invalid" }),
  ]);
  assert.deepEqual(ok.value, empty);
  assert.equal(invalid.reason.data.code, "BAD_REQUEST");
  const input = encodeURIComponent(
    JSON.stringify({ 0: { date: "2026-01-10" }, 1: { date: "invalid" } }),
  );
  const batch = await fetch(
    api.url +
      "/exchangeRates.getByDate,exchangeRates.getByDate?batch=1&input=" +
      input,
  );
  assert.equal(batch.status, 207);
  const [first, second] = await batch.json();
  assert.deepEqual(first, { result: { data: empty } });
  assert.equal(second.error.code, -32600);
  assert.equal(second.error.data.path, "exchangeRates.getByDate");
  assert.equal(second.error.data.httpStatus, 400);
  const method = await fetch(`${api.url}/exchangeRates.getByDate`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: "{}",
  });
  assert.equal(method.status, 405);
  const missing = await fetch(`${api.url}/unknown`);
  assert.equal(missing.status, 404);
  for (const origin of ["https://client.example", "https://other.example"]) {
    const opts = await fetch(`${api.url}/customRates.list`, {
      method: "OPTIONS",
      headers: {
        origin,
        "access-control-request-method": "GET",
        "access-control-request-headers": "authorization",
      },
    });
    assert.equal(
      opts.headers.get("access-control-allow-origin"),
      origin === "https://client.example" ? origin : null,
    );
    if (origin === "https://client.example") {
      assert.equal(opts.status, 204);
      assert.match(
        opts.headers.get("access-control-allow-headers"),
        /authorization/i,
      );
    }
  }
});

test("latest: midnight Caracas and gated server access", async () => {
  assert.deepEqual(await api.client().exchangeRates.getLatest.query(), empty);
  await seed();
  await fx.db.query('UPDATE "ExchangeRate" SET "validAt"=$1 WHERE id=$2', [
    "2026-01-11T12:00:00Z",
    "future",
  ]);
  const beforeMidnight = (await api.client().exchangeRates.getLatest.query())
    .USD;
  assert.deepEqual(beforeMidnight, {
    ...snapshot("10", "13.2"),
    previousRate: "12.3456789012",
    nextPublished: {
      ...snapshot("12", "14"),
      validAt: "2026-01-11T12:00:00.000Z",
    },
  });
  const next = await fx.server({
    BCV_TEST_NOW: "2026-01-11T04:00:00Z",
    GET_LATEST_REQUIRE_SERVER_KEY: "true",
  });
  try {
    for (const headers of [
      {},
      fx.users[0].headers,
      { "x-internal-api-key": "contract-key" },
      { ...trusted, "x-contract-key": "wrong" },
    ]) {
      await assert.rejects(
        next.client(headers).exchangeRates.getLatest.query(),
        fails("UNAUTHORIZED", "Trusted server key is required for getLatest."),
      );
    }
    const rates = await next.client(trusted).exchangeRates.getLatest.query();
    assert.equal(rates.USD.rate, "14");
    assert.equal(rates.USD.nextPublished, null);
  } finally {
    await next.stop();
  }
});

test("history: authentication matrix, currency restrictions, default limit and order", async () => {
  await seed();
  const history = (headers, currency = "USD", limit) =>
    api.client(headers).historicalRates.getHistory.query({ currency, limit });
  for (const headers of [
    {},
    { authorization: "Bearer invalid" },
    { "x-contract-key": "wrong" },
  ])
    await assert.rejects(history(headers), fails("UNAUTHORIZED"));
  assert.deepEqual(await history(trusted, "USD", 1), [
    { date: iso("12"), rate: "14" },
  ]);
  assert.deepEqual(
    await history({ ...trusted, authorization: "Bearer invalid" }, "USD", 1),
    [{ date: iso("12"), rate: "14" }],
  );
  await assert.rejects(
    history(trusted, "EUR"),
    fails("FORBIDDEN", "Trusted server access is limited to USD history."),
  );
  await assert.rejects(history(trusted, "USD", 0), fails("BAD_REQUEST"));
  const user = fx.users[0].headers;
  assert.deepEqual(await history({ ...user, ...trusted }, "EUR"), []);
  await fx.db.query(
    "INSERT INTO \"HistoricalExchangeRate\" (id,currency,date,rate) SELECT i::text,'EUR',date '2026-02-01'+i,i FROM generate_series(1,32) i",
  );
  const rows = await history(user, "EUR");
  assert.equal(rows.length, 30);
  assert.equal(rows[0].rate, "32");
  assert.equal(rows.at(-1).rate, "3");
});

test("custom: CRUD, isolation, decimal formats, conflicts, quota and persistent identity", async () => {
  const [owner, other] = fx.users.map((u) => api.client(u.headers).customRates);
  const forbiddenClient = api.client(trusted).customRates;
  await assert.rejects(forbiddenClient.list.query(), fails("UNAUTHORIZED"));
  await assert.rejects(
    forbiddenClient.create.mutate({ label: "X", rate: "1" }),
    fails("UNAUTHORIZED"),
  );
  for (const input of [
    { label: "!", rate: "1" },
    { label: "A", rate: "0" },
    { label: "A", rate: "x" },
    { label: "A".repeat(17), rate: "1" },
  ])
    await assert.rejects(owner.create.mutate(input), fails("BAD_REQUEST"));
  const a = await owner.create.mutate({
    label: " z ",
    rate: "1.234,5678912345",
  });
  assert.match(a.id, /^[0-9a-f-]{14}7[0-9a-f-]{21}$/);
  assert.equal(a.label, "Z");
  assert.equal(a.rate, "1234.5678912345");
  assert.equal(new Date(a.createdAt).toISOString(), a.createdAt);
  await assert.rejects(
    owner.create.mutate({ label: "z", rate: "5" }),
    fails("CONFLICT", "You already have a custom rate with that label."),
  );
  const b = await owner.create.mutate({ label: "a", rate: "1,234.56" });
  assert.deepEqual(await owner.list.query(), { maxPerUser: 2, items: [b, a] });
  assert.deepEqual(await other.list.query(), { maxPerUser: 2, items: [] });
  await assert.rejects(
    owner.create.mutate({ label: "EXTRA", rate: "1" }),
    fails("FORBIDDEN", "You can only save up to 2 custom rates."),
  );
  await assert.rejects(
    other.update.mutate({ id: a.id, rate: "9" }),
    fails("NOT_FOUND"),
  );
  await assert.rejects(other.delete.mutate({ id: a.id }), fails("NOT_FOUND"));
  await assert.rejects(owner.update.mutate({ id: a.id }), fails("BAD_REQUEST"));
  await assert.rejects(
    owner.update.mutate({ id: a.id, label: "a" }),
    fails("CONFLICT"),
  );
  await assert.rejects(
    owner.update.mutate({ id: a.id, rate: "-1" }),
    fails("BAD_REQUEST"),
  );
  const updated = await owner.update.mutate({ id: a.id, rate: "8,10" });
  assert.equal(updated.id, a.id);
  assert.equal(updated.createdAt, a.createdAt);
  assert.ok(updated.updatedAt >= a.updatedAt);
  assert.equal(updated.rate, "8.1");
  const row = (
    await fx.db.query(
      'SELECT "userId",rate::text FROM "UserCustomRate" WHERE id=$1',
      [a.id],
    )
  ).rows[0];
  assert.deepEqual(row, { userId: fx.users[0].id, rate: "8.1000000000" });
  assert.deepEqual(await owner.delete.mutate({ id: a.id }), { ok: true });
  await assert.rejects(owner.delete.mutate({ id: a.id }), fails("NOT_FOUND"));
});

test("account: deletion is idempotent and scoped to the Firebase user", async () => {
  const [a, b] = fx.users.map((u) => api.client(u.headers));
  for (const client of [a, b])
    await client.customRates.create.mutate({ label: "SAME", rate: "10" });
  await assert.rejects(
    api.client(trusted).account.delete.mutate(),
    fails("UNAUTHORIZED"),
  );
  for (let i = 0; i < 2; i++)
    assert.deepEqual(await a.account.delete.mutate(), { ok: true });
  assert.equal((await a.customRates.list.query()).items.length, 0);
  assert.equal((await b.customRates.list.query()).items.length, 1);
});

async function rateRows() {
  return (
    await fx.db.query(
      'SELECT currency,rate::text,timezone($1,"fetchedAt") AS "fetchedAt" FROM "ExchangeRate" ORDER BY currency::text',
      ["UTC"],
    )
  ).rows;
}

test("ingest: startup, corrections, idempotence, TLS policy, timeout and malformed HTML", async () => {
  let usd = "1.234,56",
    eur = "9,87",
    malformed = false,
    stalled = false,
    requests = 0;
  function serve(_, res) {
    requests++;
    if (stalled) return;
    res.end(
      'Fecha Valor: <span content="2026-01-10T00:00:00Z"></span><div id="dolar"><strong>' +
        usd +
        "</strong></div>" +
        (malformed ? "" : `<div id="euro"><strong>${eur}</strong></div>`),
    );
  }
  const cert = path.join(fx.dir, "cert.pem"),
    key = path.join(fx.dir, "key.pem");
  execFileSync(
    "openssl",
    [
      "req",
      "-x509",
      "-newkey",
      "rsa:2048",
      "-nodes",
      "-days",
      "1",
      "-subj",
      "/CN=localhost",
      "-addext",
      "subjectAltName=IP:127.0.0.1",
      "-keyout",
      key,
      "-out",
      cert,
    ],
    { stdio: "ignore" },
  );
  const plain = http.createServer(serve),
    secure = https.createServer(
      { key: await readFile(key), cert: await readFile(cert) },
      serve,
    );
  for (const s of [plain, secure]) {
    s.listen(0, "127.0.0.1");
    await once(s, "listening");
  }
  async function ingest(server, success, env = {}) {
    const proc = await fx.server({
      BCV_INGEST_ENABLED: "true",
      BCV_TEST_TIMEOUT_MS: "500",
      BCV_TEST_URL:
        (server === plain ? "http" : "https") +
        "://127.0.0.1:" +
        server.address().port,
      ...env,
    });
    try {
      await until(() =>
        success
          ? /Saved BCV rates|BCV rates unchanged/i.test(proc.logs())
          : /BCV refresh failed/i.test(proc.logs()),
      );
    } finally {
      await proc.stop();
    }
  }
  try {
    await ingest(secure, false);
    assert.deepEqual(await rateRows(), []);
    await ingest(secure, true, { BCV_ALLOW_INSECURE_TLS: "true" });
    const original = await rateRows();
    assert.deepEqual(
      original.map((r) => r.rate),
      ["9.8700000000", "1234.5600000000"],
    );
    await ingest(plain, true);
    assert.deepEqual(await rateRows(), original);
    usd = "2,01";
    await ingest(plain, true);
    const changed = await rateRows();
    assert.deepEqual(changed[0], original[0]);
    assert.equal(changed[1].rate, "2.0100000000");
    assert.ok(changed[1].fetchedAt > original[1].fetchedAt);
    usd = "7";
    eur = "99999999999";
    await ingest(plain, false);
    assert.deepEqual(await rateRows(), changed);
    malformed = true;
    await ingest(plain, false);
    stalled = true;
    await ingest(plain, false);
    assert.deepEqual(await rateRows(), changed);
    const historical = (
      await fx.db.query(
        'SELECT currency,rate::text,timezone($1,"fetchedAt") AS "fetchedAt" FROM "HistoricalExchangeRate" ORDER BY currency::text',
        ["UTC"],
      )
    ).rows;
    assert.deepEqual(historical, changed);
    assert.ok(requests >= 5);
  } finally {
    for (const s of [plain, secure]) {
      s.closeAllConnections();
      await new Promise((resolve) => s.close(resolve));
    }
  }
});

test("import: history CSV, latest by currency, rerun, replacement and invalid input", async () => {
  const filename = path.join(fx.dir, "rates.csv");
  const header =
    "fecha_operacion,fecha_valor,moneda,bs_por_moneda_venta,publicado_en";
  const rows = [
    "2026-01-09,2026-01-10,USD,1.23,2026-01-09 14:00:00",
    "2026-01-08,2026-01-09,USD,0.99,",
    "2026-01-09,2026-01-10,EUR,3,",
  ];
  await writeFile(filename, [header, ...rows].join("\n"));
  await fx.importCSV(filename);
  const first = await rateRows();
  assert.deepEqual(
    first.map((r) => r.rate),
    ["3.0000000000", "1.2300000000"],
  );
  assert.equal(first[1].fetchedAt.toISOString(), "2026-01-09T18:00:00.000Z");
  await fx.importCSV(filename);
  assert.deepEqual(await rateRows(), first);
  assert.equal(
    (await fx.db.query('SELECT id FROM "HistoricalExchangeRate"')).rowCount,
    3,
  );
  await writeFile(filename, `${header}\n${rows[1]}`);
  await fx.importCSV(filename, true);
  const remaining = await rateRows();
  assert.equal(remaining.length, 1);
  assert.equal(remaining[0].rate, "0.9900000000");
  assert.equal(
    remaining[0].fetchedAt.toISOString(),
    "2026-01-08T16:00:00.000Z",
  );
  await writeFile(filename, `${header}\n${rows[1].replace("USD", "GBP")}`);
  await assert.rejects(fx.importCSV(filename, true));
  assert.deepEqual(await rateRows(), remaining);
});

test("Small decimals, alternate numeric inputs and default trusted header", async () => {
  const custom = api.client(fx.users[0].headers).customRates;
  const tiny = await custom.create.mutate({
    label: "tiny",
    rate: "0,0000000123",
  });
  assert.equal(tiny.rate, "1.23e-8");
  await assert.rejects(
    custom.update.mutate({ id: tiny.id, rate: "1_000" }),
    fails("BAD_REQUEST"),
  );
  const hex = await custom.update.mutate({ id: tiny.id, rate: "0x10" });
  assert.equal(hex.rate, "16");
  const other = await fx.server({
    INTERNAL_API_KEY_HEADER: "",
    GET_LATEST_REQUIRE_SERVER_KEY: "true",
  });
  try {
    assert.deepEqual(
      await other
        .client({ "x-internal-api-key": "contract-key" })
        .exchangeRates.getLatest.query(),
      empty,
    );
  } finally {
    await other.stop();
  }
});
