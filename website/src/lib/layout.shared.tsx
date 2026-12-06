import type { BaseLayoutProps } from 'fumadocs-ui/layouts/shared';
import { appName, docsRoute, gitConfig, withBase } from './shared';

function OrigoGopherMark() {
  return (
    <svg
      aria-hidden="true"
      viewBox="0 0 100 100"
      fill="none"
      className="size-7 shrink-0"
    >
      <defs>
        <clipPath id="origo-nav-gopher-clip">
          <circle cx="50" cy="50" r="44" />
        </clipPath>
      </defs>
      <circle
        cx="50"
        cy="50"
        r="44"
        fill="var(--origo-ring-bg)"
        stroke="var(--origo-accent)"
        strokeWidth="6"
      />
      <g clipPath="url(#origo-nav-gopher-clip)">
        <circle cx="23" cy="33" r="9.5" fill="#69D7E4" stroke="#0A1F28" strokeWidth="3.6" />
        <circle cx="23" cy="33" r="4.1" fill="#134E5E" />
        <circle cx="77" cy="33" r="9.5" fill="#69D7E4" stroke="#0A1F28" strokeWidth="3.6" />
        <circle cx="77" cy="33" r="4.1" fill="#134E5E" />
        <path
          d="M18.5 98V54.5C18.5 33.5 32 20 50 20C68 20 81.5 33.5 81.5 54.5V98H18.5Z"
          fill="#69D7E4"
          stroke="#0A1F28"
          strokeWidth="3.8"
          strokeLinejoin="round"
        />
        <circle cx="37" cy="46.5" r="10.8" fill="#FFFFFF" stroke="#0A1F28" strokeWidth="3.2" />
        <circle cx="63" cy="46.5" r="10.8" fill="#FFFFFF" stroke="#0A1F28" strokeWidth="3.2" />
        <circle cx="39.3" cy="46" r="5" fill="#0A1F28" />
        <circle cx="60.7" cy="46" r="5" fill="#0A1F28" />
        <circle cx="41.2" cy="43.8" r="1.8" fill="#FFFFFF" />
        <circle cx="62.6" cy="43.8" r="1.8" fill="#FFFFFF" />
        <path
          d="M44.5 67.5H55.5V77C55.5 78.6 54 80 50 80C46 80 44.5 78.6 44.5 77V67.5Z"
          fill="#FFFFFF"
          stroke="#0A1F28"
          strokeWidth="3"
          strokeLinejoin="round"
        />
        <path
          d="M37 64C37 59.4 41.8 56.5 50 56.5C58.2 56.5 63 59.4 63 64C63 68.2 58.8 70.5 54.2 70.5C52.2 70.5 50.9 69.8 50 68.7C49.1 69.8 47.8 70.5 45.8 70.5C41.2 70.5 37 68.2 37 64Z"
          fill="#F4DEC7"
          stroke="#0A1F28"
          strokeWidth="3"
          strokeLinejoin="round"
        />
        <ellipse cx="50" cy="59" rx="6.2" ry="4.2" fill="#0A1F28" />
      </g>
    </svg>
  );
}

export function baseOptions(): BaseLayoutProps {
  return {
    nav: {
      title: (
        <span className="inline-flex items-center gap-2 font-semibold tracking-tight">
          <OrigoGopherMark />
          <span>{appName}</span>
        </span>
      ),
      url: withBase('/'),
    },
    links: [
      {
        text: 'Docs',
        url: docsRoute,
        active: 'nested-url',
      },
      {
        text: 'Quick Start',
        url: `${docsRoute}/quickstart`,
      },
      {
        text: 'Benchmarks',
        url: `${docsRoute}/guides/benchmarks`,
      },
      {
        text: 'pkg.go.dev',
        url: 'https://pkg.go.dev/github.com/origo-go/origo/core',
        external: true,
      },
    ],
    githubUrl: `https://github.com/${gitConfig.user}/${gitConfig.repo}`,
  };
}
