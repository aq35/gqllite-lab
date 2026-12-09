import { createApp } from 'vue'
import App from './App.vue'
import './style.css'
import { load, type ServerConfig } from './store'

// サーバーの設定（エンドポイント・上限・デバッグの可否）を読み込んでから起動する。
async function boot() {
  let cfg: ServerConfig
  try {
    const res = await fetch('./config.json')
    cfg = await res.json()
  } catch {
    cfg = {
      endpoint: '/graphql', debugAvailable: false, introspection: true, version: 'dev',
      limits: { maxDepth: 10, maxAliases: 15, maxPageSize: 100, maxCost: 0 }, persisted: '', defaultHeaders: {}, defaultQuery: '{ __typename }\n',
    }
  }
  if (cfg.endpoint.startsWith('/')) cfg.endpoint = location.origin + cfg.endpoint
  load(cfg)
  createApp(App).mount('#app')
}
boot()
