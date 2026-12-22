import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

// In development, proxy the API to an orchestrator started with `synmon all`
// (or to the api / secrets / cost services individually).
const target = process.env.SYNMON_API ?? 'http://localhost:8080';

export default defineConfig({
  plugins: [react()],
  server: {
    port: 5173,
    proxy: { '/v1': target },
  },
});
