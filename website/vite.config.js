import { defineConfig } from 'vite'
import tailwindcss from '@tailwindcss/vite'
import { fileURLToPath } from 'node:url'

export default defineConfig({
  base: './',
  build: { rolldownOptions: { input: ['index.html', 'catalog/index.html'] } },
  plugins: [tailwindcss()],
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./node_modules/liquid-glass/src', import.meta.url)),
    },
    dedupe: ['react', 'react-dom'],
  },
})
