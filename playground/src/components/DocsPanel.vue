<script setup lang="ts">
// スキーマのドキュメント（型・フィールド・引数・説明）。検索とリンクで型をたどる。
import { computed, ref } from 'vue'
import { getNamedType, isEnumType, isInputObjectType, isInterfaceType, isObjectType, isScalarType, isUnionType, type GraphQLNamedType, type GraphQLSchema } from 'graphql'

const props = defineProps<{ schema: GraphQLSchema | null }>()
const stack = ref<string[]>([])
const search = ref('')

const types = computed(() => (props.schema ? Object.values(props.schema.getTypeMap()).filter(t => !t.name.startsWith('__')) : []))
const current = computed<GraphQLNamedType | null>(() => {
  const name = stack.value[stack.value.length - 1]
  return name && props.schema ? props.schema.getType(name) ?? null : null
})
const results = computed(() => {
  const s = search.value.toLowerCase()
  if (!s) return []
  const out: { type: string; field?: string; desc?: string }[] = []
  for (const t of types.value) {
    if (t.name.toLowerCase().includes(s)) out.push({ type: t.name, desc: t.description ?? '' })
    if (isObjectType(t) || isInterfaceType(t) || isInputObjectType(t)) {
      for (const f of Object.values(t.getFields())) if (f.name.toLowerCase().includes(s)) out.push({ type: t.name, field: f.name, desc: f.description ?? '' })
    }
  }
  return out.slice(0, 50)
})
const fields = computed(() => {
  const t = current.value
  return t && (isObjectType(t) || isInterfaceType(t) || isInputObjectType(t)) ? Object.values(t.getFields()) : []
})
const kind = (t: GraphQLNamedType) =>
  isObjectType(t) ? 'type' : isInterfaceType(t) ? 'interface' : isUnionType(t) ? 'union' : isEnumType(t) ? 'enum' : isInputObjectType(t) ? 'input' : isScalarType(t) ? 'scalar' : ''
const go = (name: string) => { stack.value.push(name); search.value = '' }
const named = (t: any): string => (getNamedType(t) as unknown as GraphQLNamedType).name
</script>

<template>
  <div class="docs">
    <div v-if="!schema" class="empty">スキーマを読み込めていません（introspection が無効か、エンドポイントに接続できません）</div>
    <template v-else>
      <input v-model="search" class="search" placeholder="型・フィールドを検索" />
      <div v-if="search">
        <div v-for="r in results" :key="r.type + (r.field ?? '')" class="row link" @click="go(r.type)">
          <b>{{ r.type }}</b><span v-if="r.field">.{{ r.field }}</span>
          <div v-if="r.desc" class="desc">{{ r.desc }}</div>
        </div>
        <div v-if="!results.length" class="empty">見つかりません</div>
      </div>
      <template v-else-if="current">
        <div class="crumbs">
          <a @click="stack = []">Schema</a>
          <template v-for="(n, i) in stack" :key="i"> › <a @click="stack = stack.slice(0, i + 1)">{{ n }}</a></template>
        </div>
        <h3>{{ kind(current) }} {{ current.name }}</h3>
        <p v-if="current.description" class="desc">{{ current.description }}</p>
        <div v-for="f in fields" :key="f.name" class="field">
          <span class="fname">{{ f.name }}</span>
          <span v-if="'args' in f && f.args.length" class="args">(<template v-for="(a, i) in f.args" :key="a.name">{{ i ? ', ' : '' }}{{ a.name }}: <a @click="go(named(a.type))">{{ String(a.type) }}</a></template>)</span>:
          <a @click="go(named(f.type))">{{ String(f.type) }}</a>
          <span v-if="'deprecationReason' in f && f.deprecationReason" class="dep">deprecated: {{ f.deprecationReason }}</span>
          <div v-if="f.description" class="desc">{{ f.description }}</div>
        </div>
        <div v-if="isEnumType(current)">
          <div v-for="v in current.getValues()" :key="v.name" class="field"><span class="fname">{{ v.name }}</span><div v-if="v.description" class="desc">{{ v.description }}</div></div>
        </div>
      </template>
      <template v-else>
        <h3>Root types</h3>
        <div class="field"><span class="fname">query</span>: <a @click="go(schema.getQueryType()!.name)">{{ schema.getQueryType()?.name }}</a></div>
        <h3>All types</h3>
        <div v-for="t in types" :key="t.name" class="field"><span class="kind">{{ kind(t) }}</span> <a @click="go(t.name)">{{ t.name }}</a></div>
      </template>
    </template>
  </div>
</template>

<style scoped>
.docs { padding: 10px 14px; overflow: auto; height: 100%; }
.search { width: 100%; margin-bottom: 8px; }
.crumbs { font-size: 12px; color: var(--muted); margin-bottom: 6px; }
h3 { font-size: 13px; margin: 12px 0 6px; }
.field { padding: 4px 0; font-family: var(--mono); font-size: 12.5px; border-bottom: 1px solid var(--line); }
.fname { color: var(--key); }
.kind { color: var(--muted); display: inline-block; width: 70px; }
.desc { font-family: var(--sans); color: var(--muted); font-size: 12px; margin-top: 2px; white-space: normal; }
.dep { color: var(--warn); margin-left: 6px; }
a, .link { color: var(--accent); cursor: pointer; }
.row { padding: 4px 0; border-bottom: 1px solid var(--line); }
.empty { color: var(--muted); padding: 12px 0; }
</style>
