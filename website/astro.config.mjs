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
    build: {
      rolldownOptions: {
        output: {
          codeSplitting: {
            groups: [
              {
                name: 'd3-vendor',
                test: /[\\/]node_modules[\\/](d3-|victory-vendor)/,
                priority: 20,
              },
              {
                name: 'recharts-deps',
                test: /[\\/]node_modules[\\/](@reduxjs|redux|react-redux|reselect|immer|es-toolkit|react-is|clsx|tiny-invariant)/,
                priority: 15,
              },
              {
                name: 'recharts',
                test: /[\\/]node_modules[\\/]recharts[\\/]/,
                priority: 10,
              },
            ],
          },
        },
      },
    },
  },
});
