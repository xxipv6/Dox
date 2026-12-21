import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'
import { resolve } from 'node:path'

// Wails v3 desktop build: renders the same Vue app into web/dist, embedded by main.go.
export default defineConfig({
  root: resolve('src/renderer'),
  base: './',
  resolve: {
    alias: {
      '@renderer': resolve('src/renderer/src'),
      '@shared': resolve('src/shared')
    }
  },
  build: {
    outDir: resolve('web/dist'),
    emptyOutDir: true,
    minify: 'oxc'
  },
  plugins: [vue()]
})