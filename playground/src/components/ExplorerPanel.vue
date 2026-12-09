<script setup lang="ts">
// Explorer: スキーマの木でフィールドをチェックしてクエリを組み立てる（必須の引数は変数にする）。
import { computed, reactive, ref } from 'vue'
import type { GraphQLField, GraphQLSchema } from 'graphql'
import { buildQuery, fieldsOf, isLeaf } from '../gql'

const props = defineProps<{ schema: GraphQLSchema | null }>()
const emit = defineEmits<{ apply: [{ query: string; variables: Record<string, any> }] }>()

const checked = reactive(new Set<string>())
const expanded = reactive(new Set<string>())
const opName = ref('Explorer')

interface Row { path: string; field: GraphQLField<any, any>; depth: number; leaf: boolean }
const rows = computed<Row[]>(() => {
  const out: Row[] = []
  const q = props.schema?.getQueryType()
  if (!q) return out
  const walk = (fields: GraphQLField<any, any>[], prefix: string, depth: number) => {
    for (const f of fields) {
      const path = prefix ? `${prefix}.${f.name}` : f.name
      const leaf = isLeaf(f.type)
      out.push({ path, field: f, depth, leaf })
      if (!leaf && expanded.has(path) && depth < 8) walk(fieldsOf(f.type), path, depth + 1)
    }
  }
  walk(Object.values(q.getFields()), '', 0)
  return out
})

function toggle(r: Row) {
  if (r.leaf) {
    checked.has(r.path) ? checked.delete(r.path) : checked.add(r.path)
    return
  }
  if (expanded.has(r.path)) {
    expanded.delete(r.path)
    for (const p of [...checked]) if (p.startsWith(r.path + '.')) checked.delete(p)
  } else {
    expanded.add(r.path)
  }
}
const isOn = (r: Row) => (r.leaf ? checked.has(r.path) : expanded.has(r.path))
const required = (f: GraphQLField<any, any>) => f.args.filter(a => String(a.type).endsWith('!')).map(a => a.name)
function apply() {
  if (props.schema) emit('apply', buildQuery(props.schema, checked, opName.value || 'Explorer'))
}
</script>

<template>
  <div class="explorer">
    <div v-if="!schema" class="empty">スキーマがありません</div>
    <template v-else>
      <div class="bar">
        <input v-model="opName" placeholder="operation 名" />
        <button class="primary" :disabled="!checked.size" @click="apply">タブに反映</button>
      </div>
      <div v-for="r in rows" :key="r.path" class="row" :style="{ paddingLeft: 8 + r.depth * 14 + 'px' }" @click="toggle(r)">
        <input type="checkbox" :checked="isOn(r)" @click.stop="toggle(r)" />
        <span :class="r.leaf ? 'leaf' : 'obj'">{{ r.field.name }}</span>
        <span v-if="required(r.field).length" class="req">({{ required(r.field).join(', ') }})</span>
        <span class="type">{{ String(r.field.type) }}</span>
      </div>
    </template>
  </div>
</template>

<style scoped>
.explorer { font-size: 12.5px; }
.bar { display: flex; gap: 6px; padding: 8px; position: sticky; top: 0; background: var(--panel); }
.bar input { flex: 1; min-width: 0; }
.row { display: flex; align-items: center; gap: 6px; padding: 2px 8px; cursor: pointer; font-family: var(--mono); }
.row:hover { background: var(--hover); }
.obj { color: var(--accent); }
.leaf { color: var(--key); }
.req { color: var(--warn); }
.type { color: var(--muted); margin-left: auto; font-size: 11px; }
.empty { color: var(--muted); padding: 12px; }
</style>
