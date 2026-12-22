import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';

// The optional verified command and Compose preview use the exact deployment files in this build.
const bootstrap = readFileSync(new URL('../deploy/get-agent.sh', import.meta.url));
const agentCompose = readFileSync(new URL('../deploy/docker-compose.agent.yml', import.meta.url), 'utf8');

export default defineConfig({
  plugins: [react()],
  define: {
    __AGENT_BOOTSTRAP_SHA256__: JSON.stringify(createHash('sha256').update(bootstrap).digest('hex')),
    __AGENT_COMPOSE__: JSON.stringify(agentCompose),
  },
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
