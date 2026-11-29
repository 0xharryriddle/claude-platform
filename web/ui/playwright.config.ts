import { defineConfig } from '@playwright/test';

// Runs the built UI through the real BFF against the Edge fake backend.
// Build first: pnpm build. Uses the installed Google Chrome (no download).
export default defineConfig({
  testDir: 'e2e',
  workers: 1, // one shared fake backend whose behaviour some tests change
  use: { baseURL: 'http://127.0.0.1:18090', channel: 'chrome', headless: true },
  webServer: [
    {
      command: 'GOTOOLCHAIN=local go run ./cmd/backend --listen 127.0.0.1:18000 --token-delay 30ms',
      cwd: '../../edge',
      url: 'http://127.0.0.1:18000/healthz',
      timeout: 120_000,
    },
    {
      command: 'GOTOOLCHAIN=local go run . --listen 127.0.0.1:18090 --targets ../e2e-targets.json',
      cwd: '../bff',
      url: 'http://127.0.0.1:18090/api/targets',
      timeout: 120_000,
    },
  ],
});
