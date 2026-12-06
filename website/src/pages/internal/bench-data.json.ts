import type { APIRoute } from 'astro';
import rawData from '@/data/bench/latest.json';

export const prerender = true;

export const GET: APIRoute = () =>
  new Response(JSON.stringify(rawData), {
    headers: { 'Content-Type': 'application/json' },
  });
