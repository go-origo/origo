import type { BaseLayoutProps } from 'fumadocs-ui/layouts/shared';
import { appName, docsRoute, gitConfig, withBase } from './shared';

export function baseOptions(): BaseLayoutProps {
  return {
    nav: {
      title: (
        <span className="inline-flex items-center gap-2 font-semibold tracking-tight">
          <span className="inline-flex size-6 items-center justify-center rounded-md bg-fd-primary text-xs font-bold text-fd-primary-foreground">
            gw
          </span>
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
        text: 'pkg.go.dev',
        url: 'https://pkg.go.dev/github.com/gowuwu/gowuwu/core',
        external: true,
      },
    ],
    githubUrl: `https://github.com/${gitConfig.user}/${gitConfig.repo}`,
  };
}
