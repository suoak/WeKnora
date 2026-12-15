export interface LoadedProtectedFile {
  blob: Blob;
  blobURL: string;
  fileName: string;
  /** Private browser cache identity; never serialized or logged. */
  authorizationScope?: string;
  requiresRevalidation?: boolean;
}

export const RESOURCE_PREVIEW_EVENT = 'weknora:resource-preview';

export function responseFileName(disposition: string | null, source: string): string {
  const encoded = disposition?.match(/filename\*=UTF-8''([^;]+)/i)?.[1];
  let name = disposition?.match(/filename="([^"]+)"|filename=([^;]+)/i)?.slice(1).find(Boolean);
  if (encoded) {
    try { name = decodeURIComponent(encoded); } catch { /* use plain filename */ }
  }
  return (name || source.split('/').pop() || 'download').split(/[\\/]/).pop()!
    .replace(/[\x00-\x1f\x7f]/g, '').trim() || 'download';
}

export interface AppliedProtectedFileOptions {
  /** Scoped cards must reauthorize on every click; do not expose a DOM link. */
  requiresRevalidation?: boolean;
}

// The browser cannot render an Office document as an <img>. Keep a real
// download link as fallback; the app's preview host intercepts normal clicks.
export function applyProtectedFile(
  img: HTMLImageElement,
  file: LoadedProtectedFile,
  source: string,
  options?: AppliedProtectedFileOptions,
): HTMLAnchorElement {
  const link = img.ownerDocument.createElement('a');
  if (options?.requiresRevalidation) {
    link.dataset.protectedRevalidation = '1';
  } else {
    link.href = file.blobURL;
  }
  link.download = file.fileName;
  link.className = 'protected-resource-card';
  link.textContent = img.alt || file.fileName;
  link.title = file.fileName;
  link.dataset.protectedResource = source;
  img.replaceWith(link);
  return link;
}
