// @ts-check
import { defineConfig } from 'astro/config';
import tailwindcss from '@tailwindcss/vite';
import fumadocs from '@fumadocs/astro';

const env = /** @type {{ process?: { env?: Record<string, string | undefined> } }} */ (
  globalThis
).process?.env;
const base = env?.DOCS_BASE || '/';

export default defineConfig({
  output: 'static',
  base,
  integrations: [
    fumadocs({
      components: './src/components/mdx.tsx',
      includeProcessedMarkdown: true,
    }),
  ],
  vite: {
    plugins: [tailwindcss()],
  },
});
