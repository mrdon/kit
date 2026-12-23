import ReactMarkdown, { type Components } from 'react-markdown';
import remarkGfm from 'remark-gfm';

/**
 * True only for an image this site serves itself. Resolved the way the
 * browser would, so "//host/x" and "/\\host/x" count as another site.
 */
export function isOwnImage(src: string | undefined, origin: string): boolean {
  if (!src || !origin) return false;
  try {
    return new URL(src, origin).origin === origin;
  } catch {
    return false;
  }
}

const components: Components = {
  img({ src, alt, title }) {
    const origin = typeof window === 'undefined' ? '' : window.location.origin;
    if (typeof src === 'string' && isOwnImage(src, origin)) {
      return <img src={src} alt={alt ?? ''} title={title} />;
    }
    return <span className="muted">[image not shown{alt ? `: ${alt}` : ''}]</span>;
  },
};

/**
 * The one way to render markdown in Kit's web apps. Much of it is written by
 * a model that has read email, web pages and other text from strangers. A
 * browser fetches an image the moment it is drawn, so an image URL is a way
 * to send out whatever the model knew, with nobody clicking: images from
 * other sites are named, never loaded. internal/web/chrome sets a matching
 * Content-Security-Policy. Don't import react-markdown anywhere else
 * (web/shared/test checks).
 */
export default function Markdown({ children }: { children: string }) {
  return (
    <ReactMarkdown remarkPlugins={[remarkGfm]} components={components}>
      {children}
    </ReactMarkdown>
  );
}
