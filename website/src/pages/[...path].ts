import type { APIRoute, GetStaticPaths, InferGetStaticPropsType } from 'astro';
import { docsLlms } from '@/lib/source';

export const prerender = true;

const rawBase = (import.meta.env.BASE_URL ?? '/').replace(/\/$/, '');

export const getStaticPaths = (async () => {
  const paths: { params: { path: string }; props: { file: string } }[] = [];
  for (const file of await docsLlms.files()) {
    const trimmed = rawBase && file.startsWith(rawBase) ? file.slice(rawBase.length) : file;
    paths.push({ params: { path: decodeURI(trimmed.slice(1)) }, props: { file } });
  }
  return paths;
}) satisfies GetStaticPaths;

type Props = InferGetStaticPropsType<typeof getStaticPaths>;

export const GET: APIRoute<Props> = async ({ props }) => (await docsLlms.serve(props.file))!;
