import { useMemo, type ReactNode } from "react";
import ReactMarkdown from "react-markdown";
import remarkGfm from "remark-gfm";
import { cx, safeHttpUrl } from "../utils";

type MarkdownProps = {
  children: string;
  className?: string;
  baseUrl?: string;
  headingBase?: 3 | 4;
};

function resolveUrl(url: string, baseUrl?: string): string {
  if (!url) return "";
  try {
    const parsed = baseUrl ? new URL(url, baseUrl) : new URL(url);
    if (parsed.protocol === "http:" || parsed.protocol === "https:") return parsed.toString();
  } catch {
    // Fall back to strict absolute URL validation.
  }
  return safeHttpUrl(url) ?? "";
}

function MarkdownHeading({
  level,
  base,
  children,
}: {
  level: number;
  base: 3 | 4;
  children?: ReactNode;
}) {
  const tag = Math.min(6, base + level - 1);
  switch (tag) {
    case 3:
      return <h3>{children}</h3>;
    case 4:
      return <h4>{children}</h4>;
    case 5:
      return <h5>{children}</h5>;
    default:
      return <h6>{children}</h6>;
  }
}

function headingComponent(level: number, base: 3 | 4) {
  return function RenderHeading({ children }: { children?: ReactNode }) {
    return (
      <MarkdownHeading level={level} base={base}>
        {children}
      </MarkdownHeading>
    );
  };
}

export function Markdown({ children, className, baseUrl, headingBase = 3 }: MarkdownProps) {
  const source = children?.trim();
  const components = useMemo(
    () => ({
      a: ({
        children: linkChildren,
        href,
        title,
      }: {
        node?: unknown;
        children?: ReactNode;
        href?: string;
        title?: string;
      }) => (
        <a href={href} title={title} target="_blank" rel="noopener noreferrer nofollow">
          {linkChildren}
        </a>
      ),
      img: ({ alt }: { alt?: string }) =>
        alt ? <span className="muted">[image: {alt}]</span> : null,
      table: ({ children: tableChildren }: { children?: ReactNode }) => (
        <div className="prose-table">
          <table>{tableChildren}</table>
        </div>
      ),
      h1: headingComponent(1, headingBase),
      h2: headingComponent(2, headingBase),
      h3: headingComponent(3, headingBase),
      h4: headingComponent(4, headingBase),
      h5: headingComponent(5, headingBase),
      h6: headingComponent(6, headingBase),
    }),
    [headingBase],
  );

  if (!source) return null;

  return (
    <div className={cx("prose", className)}>
      <ReactMarkdown
        remarkPlugins={[remarkGfm]}
        skipHtml
        urlTransform={(url) => resolveUrl(url, baseUrl)}
        components={components}
      >
        {source}
      </ReactMarkdown>
    </div>
  );
}
