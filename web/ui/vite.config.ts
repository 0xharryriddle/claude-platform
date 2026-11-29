/// <reference types="vitest/config" />
import { defineConfig } from 'vite';
import { svelte } from '@sveltejs/vite-plugin-svelte';
import tailwindcss from '@tailwindcss/vite';

export default defineConfig({
  plugins: [svelte(), tailwindcss()],
  build: { outDir: '../bff/dist', emptyOutDir: true },
  server: { proxy: { '/api': 'http://127.0.0.1:8090' } },
  test: {
    include: ['src/**/*.test.ts'],
    coverage: { include: ['src/lib/**'], exclude: ['src/lib/**/*.test.ts', 'src/lib/types.ts', 'src/lib/*.css'] },
  },
});
