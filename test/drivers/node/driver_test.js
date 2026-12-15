// node-postgres (pg) through the walpin proxy, while the tenant moves between
// clusters. Each check opens its own connections, so one failure does not hide
// the next.
'use strict';
const { Client, Pool } = require('pg');

const cfg = { host: '127.0.0.1', port: 6432, database: 'acme', user: 'postgres' };
const UPSERT = "INSERT INTO items (tenant, k, v) VALUES ('acme', $1, $2)" +
  ' ON CONFLICT (tenant, k) DO UPDATE SET v = excluded.v';
let failed = 0;

async function check(name, f) {
  try {
    await f();
    console.log('ok    ' + name);
  } catch (e) {
    failed++;
    console.log('FAIL  ' + name + ': ' + String(e && e.message).replace(/\n/g, ' '));
  }
}

function expect(got, want) {
  if (JSON.stringify(got) !== JSON.stringify(want)) {
    throw new Error('got ' + JSON.stringify(got) + ', want ' + JSON.stringify(want));
  }
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function withClient(f) {
  const c = new Client(cfg);
  await c.connect();
  try { await f(c); } finally { await c.end(); }
}

async function value(c, k) {
  return (await c.query("SELECT v FROM items WHERE tenant = 'acme' AND k = $1", [k])).rows[0].v;
}

// Repeats one statement with pauses that let the pin go and the ramp move, so
// both clusters are used.
async function moving(named) {
  await withClient(async (c) => {
    const servers = new Set();
    const key = 'node-repeat-' + named;
    for (let i = 0; i < 80; i++) {
      const w = { text: UPSERT, values: [key, i] };
      const r = { text: "SELECT v, host(inet_server_addr()) AS h FROM items WHERE tenant = 'acme' AND k = $1", values: [key] };
      if (named) { w.name = 'upsert'; r.name = 'read'; }
      await c.query(w);
      const row = (await c.query(r)).rows[0];
      expect(row.v, i);
      servers.add(row.h);
      if (i % 10 === 9) await sleep(1500);
    }
    expect(servers.size, 2);
  });
}

(async () => {
  await check('named prepared statements across a moving tenant', () => moving(true));
  await check('the same, unnamed statements', () => moving(false));
  await check('transaction commit, rollback and savepoint', () => withClient(async (c) => {
    await c.query('BEGIN'); await c.query(UPSERT, ['node-tx', 1]); await c.query('COMMIT');
    await c.query('BEGIN'); await c.query(UPSERT, ['node-tx', 2]); await c.query('ROLLBACK');
    await c.query('BEGIN'); await c.query(UPSERT, ['node-tx', 3]);
    await c.query('SAVEPOINT s'); await c.query(UPSERT, ['node-tx', 4]); await c.query('ROLLBACK TO SAVEPOINT s');
    await c.query('COMMIT');
    expect(await value(c, 'node-tx'), 3);
  }));
  await check('error in a transaction, then the connection is reused', () => withClient(async (c) => {
    await c.query('BEGIN');
    let code;
    try { await c.query('SELECT 1/0'); } catch (e) { code = e.code; }
    expect(code, '22012');
    await c.query('ROLLBACK');
    expect((await c.query('SELECT 1 AS x')).rows[0].x, 1);
  }));
  await check('login settings and later changes apply inside transactions', async () => {
    const c = new Client({ ...cfg, options: '-c search_path=pg_catalog -c default_transaction_isolation=serializable', statement_timeout: 1234 });
    await c.connect();
    try {
      for (let i = 0; i < 3; i++) {
        await c.query('BEGIN');
        expect((await c.query('SHOW transaction_isolation')).rows[0].transaction_isolation, 'serializable');
        expect((await c.query('SHOW search_path')).rows[0].search_path, 'pg_catalog');
        expect((await c.query('SHOW statement_timeout')).rows[0].statement_timeout, '1234ms');
        await c.query('COMMIT');
      }
    } finally { await c.end(); }
    const d = new Client(cfg);
    await d.connect();
    try {
      await d.query('SET SESSION CHARACTERISTICS AS TRANSACTION ISOLATION LEVEL SERIALIZABLE');
      await d.query("SET search_path = 'pg_catalog'");
      await d.query('BEGIN');
      expect((await d.query('SHOW transaction_isolation')).rows[0].transaction_isolation, 'serializable');
      expect((await d.query('SHOW search_path')).rows[0].search_path, 'pg_catalog');
      await d.query('COMMIT');
    } finally { await d.end(); }
  });
  await check('eight connections at once, each reading its own writes', async () => {
    const pool = new Pool({ ...cfg, max: 8 });
    try {
      await Promise.all([...Array(8).keys()].map(async (n) => {
        const k = await pool.connect();
        try {
          for (let i = 0; i < 25; i++) {
            await k.query('BEGIN'); await k.query(UPSERT, ['node-par-' + n, i]); await k.query('COMMIT');
            expect(await value(k, 'node-par-' + n), i);
          }
        } finally { k.release(); }
      }));
    } finally { await pool.end(); }
  });
  console.log(failed === 0 ? 'all checks passed' : failed + ' checks failed');
  process.exit(failed === 0 ? 0 : 1);
})();
