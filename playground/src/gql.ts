// GraphQL まわりの処理（スキーマ取得・送信・深さの計算・コード生成・Explorer のクエリ組み立て）。
import {
  buildClientSchema, getIntrospectionQuery, parse, print, Kind, isNonNullType, getNamedType,
  isObjectType, isInterfaceType, isLeafType, isListType,
  type GraphQLSchema, type GraphQLField, type GraphQLType, type DocumentNode, type SelectionSetNode, type OperationDefinitionNode,
} from 'graphql'
import type { Env, Tab, ResponseInfo } from './store'

// expand は {{name}} を環境変数の値に置き換える。
export function expand(text: string, env: Env): string {
  return text.replace(/\{\{\s*([\w.-]+)\s*\}\}/g, (m, name) => env.vars.find(v => v.key === name)?.value ?? m)
}

export function parseJSONObject(text: string, what: string): Record<string, any> {
  if (!text.trim()) return {}
  let v: any
  try {
    v = JSON.parse(text)
  } catch (e) {
    throw new Error(`${what}: ${(e as Error).message}`)
  }
  if (v === null || typeof v !== 'object' || Array.isArray(v)) throw new Error(`${what} must be a JSON object`)
  return v
}

export interface Prepared {
  url: string
  headers: Record<string, string>
  body: { query?: string; variables: Record<string, any>; operationName?: string; extensions?: Record<string, any> }
}

// sha256 はクエリ本文のハッシュ（APQ の sha256Hash。小文字 16 進）。
export async function sha256(text: string): Promise<string> {
  const buf = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(text))
  return [...new Uint8Array(buf)].map(b => b.toString(16).padStart(2, '0')).join('')
}

// sendAPQ は APQ の手順で送る: ハッシュだけ → PERSISTED_QUERY_NOT_FOUND なら本文とハッシュ。
// 戻り値の apq は "hit"（ハッシュだけで実行できた）か "registered"（本文を送って登録した）。
export async function sendAPQ(p: Prepared): Promise<ResponseInfo> {
  const query = p.body.query ?? ''
  const extensions = { persistedQuery: { version: 1, sha256Hash: await sha256(query) } }
  const first = await send({ ...p, body: { ...p.body, query: undefined, extensions } })
  const notFound = first.json?.errors?.some((e: any) => e.extensions?.code === 'PERSISTED_QUERY_NOT_FOUND')
  if (!notFound) return { ...first, apq: 'hit' }
  const second = await send({ ...p, body: { ...p.body, extensions } })
  return { ...second, ms: first.ms + second.ms, apq: 'registered' }
}

export function prepare(tab: Tab, env: Env, debug: boolean): Prepared {
  const headers: Record<string, string> = { 'Content-Type': 'application/json' }
  for (const [k, v] of Object.entries(parseJSONObject(expand(tab.headers, env), 'Headers'))) headers[k] = String(v)
  if (debug) headers['X-Gqllite-Debug'] = '1'
  const body: Prepared['body'] = { query: tab.query, variables: parseJSONObject(expand(tab.variables, env), 'Variables') }
  if (tab.operationName) body.operationName = tab.operationName
  return { url: env.endpoint, headers, body }
}

export async function send(p: Prepared): Promise<ResponseInfo> {
  const start = performance.now()
  const at = Date.now()
  try {
    const res = await fetch(p.url, { method: 'POST', headers: p.headers, body: JSON.stringify(p.body) })
    const body = await res.text()
    const ms = performance.now() - start
    let json: any
    try {
      json = JSON.parse(body)
    } catch {
      json = undefined
    }
    return { status: res.status, ms, size: new TextEncoder().encode(body).length, body, json, at }
  } catch (e) {
    return { status: 0, ms: performance.now() - start, size: 0, body: '', error: (e as Error).message, at }
  }
}

export async function loadSchema(env: Env, headersText: string): Promise<GraphQLSchema> {
  const headers: Record<string, string> = { 'Content-Type': 'application/json' }
  try {
    for (const [k, v] of Object.entries(parseJSONObject(expand(headersText, env), 'Headers'))) headers[k] = String(v)
  } catch {
    // ヘッダーが壊れていてもスキーマは取りにいく
  }
  const res = await fetch(env.endpoint, { method: 'POST', headers, body: JSON.stringify({ query: getIntrospectionQuery() }) })
  const json = await res.json()
  if (json.errors?.length) throw new Error(json.errors[0].message)
  return buildClientSchema(json.data)
}

// ---- 送信前の解析（深さ・エイリアス・operation）----

export interface Analysis {
  operations: string[]
  depth: number
  aliases: number
  error?: string
}

export function analyze(query: string, operationName: string): Analysis {
  let doc: DocumentNode
  try {
    doc = parse(query)
  } catch (e) {
    return { operations: [], depth: 0, aliases: 0, error: (e as Error).message }
  }
  const ops = doc.definitions.filter((d): d is OperationDefinitionNode => d.kind === Kind.OPERATION_DEFINITION)
  const frags = new Map<string, SelectionSetNode>()
  for (const d of doc.definitions) if (d.kind === Kind.FRAGMENT_DEFINITION) frags.set(d.name.value, d.selectionSet)
  const op = ops.find(o => o.name?.value === operationName) ?? ops[0]
  let aliases = 0
  const depthOf = (set: SelectionSetNode | undefined, seen: Set<string>): number => {
    if (!set) return 0
    let max = 0
    for (const s of set.selections) {
      if (s.kind === Kind.FIELD) {
        if (s.name.value.startsWith('__')) continue
        if (s.alias && s.alias.value !== s.name.value) aliases++
        max = Math.max(max, 1 + depthOf(s.selectionSet, seen))
      } else if (s.kind === Kind.INLINE_FRAGMENT) {
        max = Math.max(max, depthOf(s.selectionSet, seen))
      } else if (s.kind === Kind.FRAGMENT_SPREAD && !seen.has(s.name.value)) {
        const next = new Set(seen).add(s.name.value)
        max = Math.max(max, depthOf(frags.get(s.name.value), next))
      }
    }
    return max
  }
  return {
    operations: ops.map(o => o.name?.value ?? '(anonymous)'),
    depth: op ? depthOf(op.selectionSet, new Set()) : 0,
    aliases,
  }
}

export function prettify(query: string): string {
  return print(parse(query))
}

// ---- コード生成 ----

const shellQuote = (s: string) => `'${s.replace(/'/g, `'\\''`)}'`

export function toCurl(p: Prepared): string {
  const lines = [`curl -X POST ${shellQuote(p.url)}`]
  for (const [k, v] of Object.entries(p.headers)) lines.push(`  -H ${shellQuote(`${k}: ${v}`)}`)
  lines.push(`  --data-raw ${shellQuote(JSON.stringify(p.body))}`)
  return lines.join(' \\\n')
}

export function toFetch(p: Prepared): string {
  return `const res = await fetch(${JSON.stringify(p.url)}, {
  method: 'POST',
  headers: ${JSON.stringify(p.headers, null, 2).replace(/\n/g, '\n  ')},
  body: JSON.stringify(${JSON.stringify(p.body, null, 2).replace(/\n/g, '\n  ')}),
})
const { data, errors } = await res.json()`
}

// ---- Explorer ----

export function typeString(t: GraphQLType): string {
  return String(t)
}

export function fieldsOf(t: GraphQLType): GraphQLField<any, any>[] {
  const n = getNamedType(t)
  if (isObjectType(n) || isInterfaceType(n)) return Object.values(n.getFields())
  return []
}

export function isLeaf(t: GraphQLType): boolean {
  return isLeafType(getNamedType(t))
}

// buildQuery はチェックしたパス（"carriers.nodes.name" の形）から operation を組み立てる。
// 必須の引数は変数にして、変数の雛形も返す。
export function buildQuery(schema: GraphQLSchema, checked: Set<string>, name: string): { query: string; variables: Record<string, any> } {
  const vars: string[] = []
  const varValues: Record<string, any> = {}
  const root = schema.getQueryType()
  if (!root) return { query: '', variables: {} }
  const build = (fields: GraphQLField<any, any>[], prefix: string, indent: string): string => {
    const lines: string[] = []
    for (const f of fields) {
      const path = prefix ? `${prefix}.${f.name}` : f.name
      const selectedBelow = [...checked].some(p => p === path || p.startsWith(path + '.'))
      if (!selectedBelow) continue
      let args = ''
      const req = f.args.filter(a => isNonNullType(a.type) && a.defaultValue === undefined)
      if (req.length) {
        args = '(' + req.map(a => {
          const v = `${path.replace(/\./g, '_')}_${a.name}`
          vars.push(`$${v}: ${String(a.type)}`)
          varValues[v] = sampleValue(a.type)
          return `${a.name}: $${v}`
        }).join(', ') + ')'
      }
      if (isLeaf(f.type)) {
        lines.push(`${indent}${f.name}${args}`)
      } else {
        const inner = build(fieldsOf(f.type), path, indent + '  ')
        lines.push(`${indent}${f.name}${args} {\n${inner || `${indent}  __typename`}\n${indent}}`)
      }
    }
    return lines.join('\n')
  }
  const body = build(Object.values(root.getFields()), '', '  ')
  const sig = vars.length ? `(${vars.join(', ')})` : ''
  return { query: `query ${name}${sig} {\n${body}\n}\n`, variables: varValues }
}

function sampleValue(t: GraphQLType): any {
  const n = getNamedType(t)
  if (isListType(isNonNullType(t) ? t.ofType : t)) return []
  switch (n.name) {
    case 'Int': return 0
    case 'Float': return 0
    case 'Boolean': return false
    default: return ''
  }
}

// ---- 差分 ----

export interface DiffLine { kind: ' ' | '+' | '-'; text: string }

// lineDiff は行単位の最長共通部分列で差分を作る（レスポンスの比較用。大きすぎるときは打ち切る）。
export function lineDiff(a: string, b: string): DiffLine[] {
  const x = a.split('\n'), y = b.split('\n')
  if (x.length * y.length > 4_000_000) return [{ kind: ' ', text: '(too large to diff)' }]
  const dp: number[][] = Array.from({ length: x.length + 1 }, () => new Array(y.length + 1).fill(0))
  for (let i = x.length - 1; i >= 0; i--)
    for (let j = y.length - 1; j >= 0; j--)
      dp[i][j] = x[i] === y[j] ? dp[i + 1][j + 1] + 1 : Math.max(dp[i + 1][j], dp[i][j + 1])
  const out: DiffLine[] = []
  let i = 0, j = 0
  while (i < x.length && j < y.length) {
    if (x[i] === y[j]) { out.push({ kind: ' ', text: x[i] }); i++; j++ }
    else if (dp[i + 1][j] >= dp[i][j + 1]) out.push({ kind: '-', text: x[i++] })
    else out.push({ kind: '+', text: y[j++] })
  }
  while (i < x.length) out.push({ kind: '-', text: x[i++] })
  while (j < y.length) out.push({ kind: '+', text: y[j++] })
  return out
}

export function formatBytes(n: number): string {
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`
  return `${(n / 1024 / 1024).toFixed(1)} MB`
}
