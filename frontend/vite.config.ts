import { defineConfig, type Plugin } from 'vite'
import react from '@vitejs/plugin-react'
import { assertBuildOnlyRuntimeBoundary } from '../scripts/frontend-npm-audit-disposition.mjs'

function buildOnlyAuditBoundary(): Plugin {
  return {
    name: 'streamclone-build-only-audit-boundary',
    apply: 'build',
    generateBundle(_options, bundle) {
      assertBuildOnlyRuntimeBoundary(bundle)
    },
  }
}

const cssEntry =
  process.env.STREAMCLONE_CSS_ENTRY === '.streamclone.css'
    ? './.streamclone.css'
    : './src/index.css'

const usePollingWatch = Boolean(
  (globalThis as typeof globalThis & {
    process?: {
      env?: Record<string, string | undefined>
    }
  }).process?.env?.WSL_DISTRO_NAME,
)

export default defineConfig({
  plugins: [react(), buildOnlyAuditBoundary()],
  resolve: {
    alias: {
      'streamclone-global-css': cssEntry,
    },
  },
  css: {
    // Dev uses src/index.css (@tailwind). Production build precompiles via tailwind CLI.
    transformer: process.env.STREAMCLONE_CSS_ENTRY ? undefined : 'postcss',
  },
  server: {
    watch: usePollingWatch
      ? {
          usePolling: true,
          interval: 150,
        }
      : undefined,
    proxy: {
      '/live': {
        target: 'http://localhost:8888',
        changeOrigin: true,
      },
      '/emotes': {
        target: 'http://localhost:8084',
        changeOrigin: true,
      },
      '/v1/auth': {
        target: 'http://localhost:8083',
        changeOrigin: true,
      },
      '/v1/me': {
        target: 'http://localhost:8083',
        changeOrigin: true,
      },
      '/v1/logout': {
        target: 'http://localhost:8083',
        changeOrigin: true,
      },
      '/v1/followed': {
        target: 'http://localhost:8081',
        changeOrigin: true,
      },
      '/v1/ws': {
        target: 'ws://localhost:8083',
        ws: true,
        changeOrigin: true,
      },
      '/v1/streams': {
        target: 'http://localhost:8081',
        changeOrigin: true,
      },
      '^/v1/stream(/|$)': {
        target: 'http://localhost:8082',
        changeOrigin: true,
      },
      '^/v1/channels/.*/emotes': {
        target: 'http://localhost:8084',
        changeOrigin: true,
      },
      '/v1/channels': {
        target: 'http://localhost:8081',
        changeOrigin: true,
      },
      '/v1/emotes': {
        target: 'http://localhost:8084',
        changeOrigin: true,
      },
      '/v1/sets': {
        target: 'http://localhost:8084',
        changeOrigin: true,
      },
      '/v1/seed': {
        target: 'http://localhost:8084',
        changeOrigin: true,
      },
      '/v1': {
        target: 'http://localhost:8081',
        changeOrigin: true,
      },
    },
  },
  build: {
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (id.includes('/components/Channel.tsx') || id.includes('/components/channel/')) return 'channel'
          if (!id.includes('node_modules')) return undefined
          if (id.includes('/react/') || id.includes('/react-dom/')) return 'react'
          if (id.includes('/react-router-dom/') || id.includes('/react-router/') || id.includes('/@tanstack/react-query/')) return 'app-core'
          if (id.includes('/zustand/') || id.includes('/@tanstack/react-virtual/')) return 'chat'
          if (id.includes('/hls.js/')) return 'hls'
          return undefined
        },
      },
    },
  },
})
