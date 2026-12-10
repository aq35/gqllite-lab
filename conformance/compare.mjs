// gqllite の結果（Go のテストが書いた JSON）を graphql-js（package.json で固定した版）と比べる。
//
//   GQLLITE_CONFORMANCE_OUT=$PWD/gqllite.json go test ./gqllite -run TestConformanceExport
//   node conformance/compare.mjs gqllite.json
//
// 比べるもの（メッセージの文言は実装ごとに違うので比べない）:
//   - data の有無（要求エラーなら data を返さない）と、data の値
//   - errors の件数と、それぞれの path（順序は問わない）と locations の有無
//   - 標準の introspection の結果から buildClientSchema で作ったスキーマが、元の SDL と同じであること
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import {
  version,
  buildSchema,
  graphql,
  buildClientSchema,
  printSchema,
  lexicographicSortSchema,
} from "graphql";

const here = dirname(fileURLToPath(import.meta.url));
const sdl = readFileSync(join(here, "schema.graphqls"), "utf8");
const cases = JSON.parse(readFileSync(join(here, "cases.json"), "utf8"));
const introspectionQuery = readFileSync(join(here, "introspection.graphql"), "utf8");
const got = JSON.parse(readFileSync(process.argv[2], "utf8"));

// conformance_test.go と同じデータ
const big = 2 ** 40;
const boom = () => {
  throw new Error("boom");
};
// キーを並べ替えて JSON にする（Go の encoding/json と同じ）
const canon = (x) => {
  if (Array.isArray(x)) return "[" + x.map(canon).join(",") + "]";
  if (x !== null && typeof x === "object") {
    return "{" + Object.keys(x).sort().map((k) => JSON.stringify(k) + ":" + canon(x[k])).join(",") + "}";
  }
  return JSON.stringify(x);
};
const V = {
  a: [1, null],
  b: [1, big],
  c: [1, null],
  d: [big],
  nested: [[1, 2], [], null],
  colors: ["RED", "PURPLE"],
  emptyList: [],
  nullList: null,
  ok: "ok",
  fail: boom,
  old: "old",
  w: { x: 1, y: null },
  ws: [
    { x: 1, y: "a" },
    { x: big, y: "b" },
  ],
  echo: (args) => canon(args),
};
const M = { ok: "ok", fail: boom };
const rootValue = { v: () => V, must: () => M };
const schema = buildSchema(sdl);

const summarize = (res) => ({
  hasData: Object.prototype.hasOwnProperty.call(res, "data"),
  data: res.data === undefined ? undefined : JSON.parse(JSON.stringify(res.data)),
  errors: (res.errors ?? [])
    .map((e) => JSON.stringify({ path: e.path ?? null, locations: Array.isArray(e.locations) && e.locations.length > 0 }))
    .sort(),
});

let failed = 0;
const check = (name, a, b) => {
  const sa = JSON.stringify(a);
  const sb = JSON.stringify(b);
  if (sa !== sb) {
    failed++;
    console.log(`FAIL ${name}\n  graphql-js: ${sb}\n  gqllite:    ${sa}`);
  } else {
    console.log(`ok   ${name}`);
  }
};

console.log(`graphql-js ${version}`);
const byName = new Map(got.cases.map((c) => [c.name, c.result]));
for (const c of cases) {
  const want = await graphql({ schema, source: c.query, rootValue, variableValues: c.variables });
  const mine = byName.get(c.name);
  if (!mine) {
    failed++;
    console.log(`FAIL ${c.name}: missing from gqllite output`);
    continue;
  }
  const w = summarize(want);
  const g = summarize(mine);
  // 要求エラー（data なし）は件数を問わない（graphql-js は検証エラーをすべて返し、gqllite は最初の 1 件で止める場合がある）
  if (!w.hasData && !g.hasData && w.errors.length > 0 && g.errors.length > 0) {
    check(c.name, { hasData: false, errors: true }, { hasData: false, errors: true });
    continue;
  }
  check(c.name, g, w);
}

// introspection → buildClientSchema の相互運用
const intro = got.introspection;
if (intro.errors) {
  failed++;
  console.log("FAIL introspection: " + JSON.stringify(intro.errors));
} else {
  const client = buildClientSchema(intro.data);
  const a = printSchema(lexicographicSortSchema(client));
  const b = printSchema(lexicographicSortSchema(schema));
  if (a !== b) {
    failed++;
    console.log("FAIL introspection round trip\n--- graphql-js\n" + b + "\n--- from gqllite introspection\n" + a);
  } else {
    console.log("ok   introspection → buildClientSchema → printSchema");
  }
  // 型・ディレクティブの並び順は仕様で決まっていないので、名前で並べ替えてから比べる
  const norm = (d) => {
    const x = JSON.parse(JSON.stringify(d));
    const byName = (a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0);
    x.__schema.types.sort(byName);
    x.__schema.directives.sort(byName);
    return x;
  };
  const ref = await graphql({ schema, source: introspectionQuery });
  const a2 = norm(intro.data);
  const b2 = norm(ref.data);
  // 既知の差: ディレクティブの非推奨のフィールド。graphql-js 16.15 にはあり、gqllite（gqlparser のメタスキーマ）には無い。
  // docs/conformance.md の「既知の差」と同じ。ここに無い差はすべて失敗にする。
  const known = [];
  const dir = b2.__schema.types.find((t) => t.name === "__Directive");
  dir.fields = dir.fields.filter((f) => {
    const drop = f.name === "isDeprecated" || f.name === "deprecationReason";
    if (drop) known.push(`__Directive.${f.name}`);
    return !drop;
  });
  const sch = b2.__schema.types.find((t) => t.name === "__Schema");
  for (const f of sch.fields) {
    if (f.name === "directives" && f.args.some((a) => a.name === "includeDeprecated")) {
      f.args = f.args.filter((a) => a.name !== "includeDeprecated");
      known.push("__Schema.directives(includeDeprecated:)");
    }
  }
  for (const k of known) console.log(`known ${k} (present in graphql-js 16.15, missing in gqllite; see docs/conformance.md)`);
  for (const t of b2.__schema.types) {
    const mine = a2.__schema.types.find((x) => x.name === t.name);
    check(`introspection type ${t.name}`, mine ?? null, t);
  }
  check("introspection type names", a2.__schema.types.map((t) => t.name), b2.__schema.types.map((t) => t.name));
  for (const d of b2.__schema.directives) {
    const mine = a2.__schema.directives.find((x) => x.name === d.name);
    check(`introspection directive @${d.name}`, mine ?? null, d);
  }
  check("introspection directive names", a2.__schema.directives.map((t) => t.name), b2.__schema.directives.map((t) => t.name));
  const { types: _t, directives: _d, ...restA } = a2.__schema;
  const { types: _t2, directives: _d2, ...restB } = b2.__schema;
  check("introspection __schema", restA, restB);
}

if (failed > 0) {
  console.log(`\n${failed} difference(s)`);
  process.exit(1);
}
console.log("\nall cases match");
