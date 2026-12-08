import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'

// ビルド成果物は Go の go:embed で同梱する（外部 CDN に依存しない）。
export default defineConfig({
  base: './',
  plugins: [vue()],
  build: {
    outDir: '../gqllite/playground/dist',
    emptyOutDir: true,
    chunkSizeWarningLimit: 2000,
    rollupOptions: { output: { entryFileNames: 'assets/app.js', chunkFileNames: 'assets/[name].js', assetFileNames: 'assets/[name][extname]' } },
  },
  server: {
    proxy: { '/graphql': 'http://localhost:8080', '/playground/config.json': 'http://localhost:8080' },
  },
})
