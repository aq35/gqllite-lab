<script setup lang="ts">
// CodeMirror 6 のラッパー。GraphQL はスキーマ連動の補完・検証（cm6-graphql）、JSON は構文の色分け。
import { onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { EditorView, keymap } from '@codemirror/view'
import { Compartment, EditorState, Prec } from '@codemirror/state'
import { basicSetup } from 'codemirror'
import { json } from '@codemirror/lang-json'
import { oneDark } from '@codemirror/theme-one-dark'
import { graphql, updateSchema } from 'cm6-graphql'
import type { GraphQLSchema } from 'graphql'

const props = defineProps<{
  modelValue: string
  language: 'graphql' | 'json'
  schema?: GraphQLSchema | null
  dark?: boolean
  readonly?: boolean
}>()
const emit = defineEmits<{ 'update:modelValue': [string]; run: [] }>()

const host = ref<HTMLElement>()
let view: EditorView | null = null
const theme = new Compartment()

const runKey = Prec.highest(keymap.of([{ key: 'Mod-Enter', run: () => { emit('run'); return true } }]))

onMounted(() => {
  const lang = props.language === 'graphql' ? graphql(props.schema ?? undefined) : [json()]
  view = new EditorView({
    parent: host.value!,
    state: EditorState.create({
      doc: props.modelValue,
      extensions: [
        runKey,
        basicSetup,
        lang,
        theme.of(props.dark ? oneDark : []),
        EditorState.readOnly.of(!!props.readonly),
        EditorView.updateListener.of(u => {
          if (u.docChanged) emit('update:modelValue', u.state.doc.toString())
        }),
        EditorView.theme({ '&': { height: '100%' }, '.cm-scroller': { fontFamily: 'var(--mono)', fontSize: '13px' } }),
      ],
    }),
  })
})

onBeforeUnmount(() => view?.destroy())

watch(() => props.modelValue, v => {
  if (view && v !== view.state.doc.toString()) {
    view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: v } })
  }
})
watch(() => props.schema, s => {
  if (view && props.language === 'graphql') updateSchema(view, s ?? undefined)
})
watch(() => props.dark, d => view?.dispatch({ effects: theme.reconfigure(d ? oneDark : []) }))
</script>

<template>
  <div ref="host" class="code-editor" />
</template>

<style scoped>
.code-editor { height: 100%; overflow: hidden; }
</style>
