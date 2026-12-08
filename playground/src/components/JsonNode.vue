<script setup lang="ts">
// JSON の木表示（折りたたみ・検索語の強調）。
import { computed, ref, watch } from 'vue'

defineOptions({ name: 'JsonNode' })
const props = defineProps<{ value: any; name?: string | number; depth: number; search: string; last?: boolean }>()

const isObj = computed(() => props.value !== null && typeof props.value === 'object')
const isArr = computed(() => Array.isArray(props.value))
const entries = computed<[string | number, any][]>(() =>
  isArr.value ? (props.value as any[]).map((v, i) => [i, v]) : Object.entries(props.value ?? {}),
)
const matches = (v: any): boolean => {
  const s = props.search.toLowerCase()
  if (!s) return false
  if (v !== null && typeof v === 'object') return Object.entries(v).some(([k, x]) => k.toLowerCase().includes(s) || matches(x))
  return String(v).toLowerCase().includes(s)
}
const open = ref(props.depth < 6)
watch(() => props.search, s => { if (s && isObj.value && matches(props.value)) open.value = true })

const hit = (text: string) => !!props.search && text.toLowerCase().includes(props.search.toLowerCase())
const scalar = computed(() => (typeof props.value === 'string' ? JSON.stringify(props.value) : String(props.value)))
const cls = computed(() => (props.value === null ? 'null' : typeof props.value))
</script>

<template>
  <div class="jn">
    <template v-if="isObj">
      <span class="toggle" @click="open = !open">{{ open ? '▾' : '▸' }}</span>
      <span v-if="name !== undefined" class="key" :class="{ hit: hit(String(name)) }">{{ typeof name === 'number' ? name : JSON.stringify(name) }}: </span>
      <span>{{ isArr ? '[' : '{' }}</span>
      <span v-if="!open" class="summary" @click="open = true"> {{ entries.length }} {{ isArr ? 'items' : 'keys' }} {{ isArr ? ']' : '}' }}</span>
      <div v-if="open" class="children">
        <JsonNode v-for="([k, v], i) in entries" :key="k" :name="isArr ? undefined : k" :value="v" :depth="depth + 1" :search="search" :last="i === entries.length - 1" />
      </div>
      <span v-if="open">{{ isArr ? ']' : '}' }}</span><span v-if="!last">,</span>
    </template>
    <template v-else>
      <span class="toggle" />
      <span v-if="name !== undefined" class="key" :class="{ hit: hit(String(name)) }">{{ JSON.stringify(name) }}: </span>
      <span :class="['val', cls, { hit: hit(scalar) }]">{{ scalar }}</span><span v-if="!last">,</span>
    </template>
  </div>
</template>

<style scoped>
.jn { font-family: var(--mono); font-size: 12.5px; line-height: 1.55; white-space: nowrap; }
.children { padding-left: 16px; }
.toggle { display: inline-block; width: 14px; cursor: pointer; color: var(--muted); user-select: none; }
.summary { color: var(--muted); cursor: pointer; }
.key { color: var(--key); }
.val.string { color: var(--str); }
.val.number { color: var(--num); }
.val.boolean { color: var(--bool); }
.val.null { color: var(--muted); }
.hit { background: var(--hit); border-radius: 2px; }
</style>
