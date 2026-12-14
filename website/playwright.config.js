import { defineConfig } from '@playwright/test'

export default defineConfig({
  webServer: {
    command: 'npm exec vite -- preview --host 127.0.0.1 --port 4188 --strictPort',
    url: 'http://127.0.0.1:4188',
  },
  use: { baseURL: 'http://127.0.0.1:4188' },
})
