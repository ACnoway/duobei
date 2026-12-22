import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';

// Pin the downloaded bootstrap to the source that built this console, even on preview builds.
const bootstrap = readFileSync(new URL('../deploy/get-agent.sh', import.meta.url));

export default defineConfig({
  plugins: [react()],
  define: { __AGENT_BOOTSTRAP_SHA256__: JSON.stringify(createHash('sha256').update(bootstrap).digest('hex')) },
  server: {
    port: 5173,
    proxy: {
      '/api': 'http://127.0.0.1:8090',
    },
  },
  build: {
    outDir: 'dist',
    emptyOutDir: true,
  },
});
