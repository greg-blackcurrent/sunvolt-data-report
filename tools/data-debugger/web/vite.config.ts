import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

// In dev, the Go server (data-debugger serve) answers /api.
export default defineConfig({
  plugins: [react()],
  server: { proxy: { '/api': 'http://localhost:8080' } },
  build: { outDir: 'dist', emptyOutDir: true, chunkSizeWarningLimit: 1500 },
});
