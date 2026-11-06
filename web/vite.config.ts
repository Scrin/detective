import { defineConfig } from 'vitest/config'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'

// The build goes straight into the Go package that embeds it (go build -tags embed). In development, /api goes to a
// local `detective serve` or `detective run`, on port 8080 unless DETECTIVE_API says otherwise.
export default defineConfig({
  plugins: [react(), tailwindcss()],
  build: { outDir: '../internal/webui/dist', emptyOutDir: true },
  server: {
    proxy: { '/api': process.env.DETECTIVE_API ?? 'http://127.0.0.1:8080' },
  },
  test: {
    environment: 'jsdom',
    setupFiles: ['./src/test/setup.ts'],
  },
})
