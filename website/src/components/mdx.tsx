import defaultMdxComponents from 'fumadocs-ui/mdx';
import { Accordion, Accordions } from 'fumadocs-ui/components/accordion';
import { Step, Steps } from 'fumadocs-ui/components/steps';
import { Tab, Tabs } from 'fumadocs-ui/components/tabs';
import { DocsBody } from 'fumadocs-ui/layouts/docs/page';
import { withBase } from '@/lib/shared';
import type { MDXComponents } from 'mdx/types';

function docsHref(href?: string) {
  return href?.startsWith('/docs/') ? withBase(href) : href;
}

const { a: Link, Card } = defaultMdxComponents;

export function getMDXComponents(components?: MDXComponents) {
  return {
    ...defaultMdxComponents,
    a: (props) => <Link {...props} href={docsHref(props.href)} />,
    Card: (props: React.ComponentProps<typeof Card>) => <Card {...props} href={docsHref(props.href)} />,
    Accordion,
    Accordions,
    Step,
    Steps,
    Tab,
    Tabs,
    ...components,
  } satisfies MDXComponents;
}

export default getMDXComponents({ wrapper: (props) => <DocsBody {...props} className="docs-content" /> });
