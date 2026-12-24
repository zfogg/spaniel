import { defineConfig } from 'vitest/config'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import path from 'path'

// The local development daemon serves the API on :8080. `make dev` can still
// override this when it starts a dedicated backend.
const apiTarget = process.env.SPANIEL_API_URL ?? 'http://127.0.0.1:8080'

export default defineConfig({
  plugins: [tailwindcss(), react()],
  resolve: {
    alias: {
      '@': path.resolve(__dirname, './src'),
    },
  },
  build: {
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (
            /node_modules[\\/](?:\.pnpm[\\/][^\\/]+[\\/]node_modules[\\/])?react-router(?:-dom)?[\\/]/.test(
              id,
            )
          ) {
            return 'router'
          }
          if (
            /node_modules[\\/](?:\.pnpm[\\/][^\\/]+[\\/]node_modules[\\/])?(?:@opentelemetry|@zfogg[\\/]gotel)[\\/]/.test(
              id,
            )
          ) {
            return 'telemetry'
          }
        },
      },
    },
  },
  test: {
    // Keep jsdom workers from exhausting local CPU and memory and timing out.
    maxWorkers: 4,
    // Node by default; tsx component tests opt into jsdom via the file-level
    // // @vitest-environment jsdom pragma.
    environment: 'node',
    include: ['src/**/*.test.ts', 'src/**/*.test.tsx'],
  },
  server: {
    port: 5173,
    proxy: {
      '/api': apiTarget,
      '/mcp': apiTarget,
      '/v1/traces': apiTarget,
      '/ws': {
        target: apiTarget.replace(/^http/, 'ws'),
        ws: true,
      },
    },
  },
})
