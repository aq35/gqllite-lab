// typegen は現在の operation の結果と変数の TypeScript 型を作る（スキーマとクエリだけから。サーバーには問い合わせない）。
// Union / Interface は具体的な型ごとの判別可能 Union（__typename を選んでいれば絞り込める）にする。
import {
  parse, Kind, isNonNullType, isListType, isEnumType, isInputObjectType, isAbstractType, isObjectType, isScalarType,
  getNamedType, typeFromAST,
  type GraphQLSchema, type GraphQLType, type GraphQLObjectType, type GraphQLNamedType, type GraphQLInputType,
  type SelectionSetNode, type FieldNode, type FragmentDefinitionNode, type OperationDefinitionNode,
} from 'graphql'

const scalars: Record<string, string> = { ID: 'string', String: 'string', Int: 'number', Float: 'number', Boolean: 'boolean', DateTime: 'string' }

const pascal = (s: string) => s.replace(/(^|[_\s-])(\w)/g, (_, __, c: string) => c.toUpperCase())

export function genTypes(schema: GraphQLSchema, query: string, operationName: string): string {
  const doc = parse(query)
  const ops = doc.definitions.filter((d): d is OperationDefinitionNode => d.kind === Kind.OPERATION_DEFINITION)
  const op = ops.find(o => (o.name?.value ?? '') === operationName) ?? ops[0]
  if (!op) throw new Error('no operation')
  const frags = new Map<string, FragmentDefinitionNode>()
  for (const d of doc.definitions) if (d.kind === Kind.FRAGMENT_DEFINITION) frags.set(d.name.value, d)
  const root = schema.getQueryType()
  if (!root) throw new Error('schema has no Query type')

  const applies = (cond: string | undefined, t: GraphQLObjectType): boolean => {
    if (!cond || cond === t.name) return true
    const c = schema.getType(cond)
    return !!c && isAbstractType(c) && schema.isSubType(c, t)
  }

  // collect は具体的な型 t のときに効くフィールドを、レスポンスのキーごとに集める
  const collect = (sets: SelectionSetNode[], t: GraphQLObjectType, out = new Map<string, FieldNode[]>(), seen = new Set<string>()) => {
    for (const set of sets) {
      for (const s of set.selections) {
        if (s.kind === Kind.FIELD) {
          const key = s.alias?.value ?? s.name.value
          if (!out.has(key)) out.set(key, [])
          out.get(key)!.push(s)
        } else if (s.kind === Kind.INLINE_FRAGMENT) {
          if (applies(s.typeCondition?.name.value, t)) collect([s.selectionSet], t, out, seen)
        } else if (s.kind === Kind.FRAGMENT_SPREAD && !seen.has(s.name.value)) {
          const f = frags.get(s.name.value)
          if (f && applies(f.typeCondition.name.value, t)) collect([f.selectionSet], t, out, new Set(seen).add(s.name.value))
        }
      }
    }
    return out
  }

  const objectOf = (sets: SelectionSetNode[], t: GraphQLObjectType, indent: string): string => {
    const lines: string[] = []
    for (const [key, nodes] of collect(sets, t)) {
      const name = nodes[0].name.value
      if (name === '__typename') {
        lines.push(`${indent}  ${key}: '${t.name}'`)
        continue
      }
      const f = t.getFields()[name]
      if (!f) {
        lines.push(`${indent}  ${key}: unknown // ${t.name}.${name} はスキーマに無い`)
        continue
      }
      const subs = nodes.map(n => n.selectionSet).filter((x): x is SelectionSetNode => !!x)
      const desc = f.description ? `${indent}  /** ${f.description.replace(/\*\//g, '* /').replace(/\n/g, ' ')} */\n` : ''
      lines.push(`${desc}${indent}  ${key}: ${outputType(f.type, subs, indent + '  ')}`)
    }
    return `{\n${lines.join('\n')}\n${indent}}`
  }

  const selectionOf = (named: GraphQLNamedType, subs: SelectionSetNode[], indent: string): string => {
    if (isScalarType(named)) return scalars[named.name] ?? 'unknown'
    if (isEnumType(named)) return named.getValues().map(v => `'${v.name}'`).join(' | ')
    if (isObjectType(named)) return objectOf(subs, named, indent)
    if (isAbstractType(named)) {
      const variants = [...new Set(schema.getPossibleTypes(named).map(t => objectOf(subs, t, indent)))]
      return variants.length === 1 ? variants[0] : variants.map(v => `(${v})`).join(' | ')
    }
    return 'unknown'
  }

  const outputType = (t: GraphQLType, subs: SelectionSetNode[], indent: string): string => {
    const nonNull = isNonNullType(t)
    const inner = nonNull ? t.ofType : t
    let s: string
    if (isListType(inner)) s = `Array<${outputType(inner.ofType, subs, indent)}>`
    else s = selectionOf(getNamedType(inner), subs, indent)
    return nonNull ? s : `${s} | null`
  }

  const inputType = (t: GraphQLInputType, indent: string): string => {
    const nonNull = isNonNullType(t)
    const inner = nonNull ? t.ofType : t
    let s: string
    if (isListType(inner)) s = `Array<${inputType(inner.ofType, indent)}>`
    else {
      const n = getNamedType(inner)
      if (isScalarType(n)) s = scalars[n.name] ?? 'unknown'
      else if (isEnumType(n)) s = n.getValues().map(v => `'${v.name}'`).join(' | ')
      else if (isInputObjectType(n)) {
        const fs = Object.values(n.getFields()).map(f => `${indent}  ${f.name}${isNonNullType(f.type) && f.defaultValue === undefined ? '' : '?'}: ${inputType(f.type, indent + '  ')}`)
        s = `{\n${fs.join('\n')}\n${indent}}`
      } else s = 'unknown'
    }
    return nonNull ? s : `${s} | null`
  }

  const base = pascal(op.name?.value ?? 'Anonymous') + 'Query'
  const vars = (op.variableDefinitions ?? []).map(v => {
    const t = typeFromAST(schema, v.type as any) as GraphQLInputType | undefined
    const optional = !t || !isNonNullType(t) || !!v.defaultValue
    return `  ${v.variable.name.value}${optional ? '?' : ''}: ${t ? inputType(t, '  ') : 'unknown'}`
  })
  return [
    `export type ${base}Variables = ${vars.length ? `{\n${vars.join('\n')}\n}` : 'Record<string, never>'}`,
    '',
    `export type ${base} = ${objectOf([op.selectionSet], root, '')}`,
    '',
  ].join('\n')
}
