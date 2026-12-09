import { fileURLToPath } from 'node:url'
import react from '@vitejs/plugin-react'
import tailwind from '@tailwindcss/vite'
import { defineConfig } from 'vite'
export default defineConfig({
  base: '/admin/',
  plugins: [react(), tailwind()],
  resolve: {
    extensions: [
      '.gateway.tsx',
      '.gateway.ts',
      '.mjs',
      '.js',
      '.mts',
      '.ts',
      '.jsx',
      '.tsx',
      '.json',
    ],
    alias: { '@': fileURLToPath(new URL('./src', import.meta.url)) },
  },
  server: { host: '127.0.0.1', proxy: { '/admin/api': 'http://127.0.0.1:8080' } },
})
