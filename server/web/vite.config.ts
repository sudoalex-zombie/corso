import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// The build lands in the Go embed directory. `npm run dev` proxies the API
// to a local server started with --tls off --listen :8080.
export default defineConfig({
  plugins: [react()],
  build: { outDir: '../internal/webdist/dist', emptyOutDir: true, sourcemap: false },
  server: { proxy: { '/api': 'http://localhost:8080' } },
})
