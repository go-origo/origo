import { createGetUrl } from 'fumadocs-core/source';

const rawBase = (import.meta.env.BASE_URL ?? '/').replace(/\/$/, '');

export function withBase(path: string): string {
  if (!path.startsWith('/')) return `${rawBase}/${path}`;
  return rawBase ? `${rawBase}${path}` : path;
}

export const appName = 'Origo';
export const docsRoute = withBase('/docs');
export const docsImageRoute = withBase('/og/docs');

export const gitConfig = {
  user: 'origo-go',
  repo: 'origo',
  branch: 'main',
};

const getImageUrl = createGetUrl(docsImageRoute);

export function getPageImageUrl(page: { slugs: string[]; locale?: string }) {
  const segments = [...page.slugs, 'image.webp'];

  return { segments, url: getImageUrl(segments, page.locale) };
}
