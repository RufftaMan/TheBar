export class ApiError extends Error {
  constructor(
    public status: number,
    message: string,
    public body: any = null,
  ) {
    super(message);
  }
}

// The session cookie isn't enough for the API: cookies aren't separated by port,
// so other web apps on this address receive it too. The token handed out at login
// is kept in localStorage, which is per port, and goes along with every request.
const TOKEN = 'thebar.token';

export function token(): string {
  return localStorage.getItem(TOKEN) || '';
}

/** Store what a login, setup or password change returned; '' forgets it. */
export function setToken(t: string) {
  if (t) localStorage.setItem(TOKEN, t);
  else localStorage.removeItem(TOKEN);
}

/** The header every request carries. Without a session it only says "same origin". */
function headers(t = token()): Record<string, string> {
  return { 'X-TheBar': t || '1' };
}

/** The server no longer accepts `used`: back to the login screen. */
function sessionGone(used: string) {
  // unless another tab has logged in meanwhile, then reloading picks that up
  if (token() === used) setToken('');
  location.reload();
}

async function req<T>(method: string, url: string, body?: unknown): Promise<T> {
  const used = token();
  const res = await fetch(url, {
    method,
    headers: {
      ...headers(used),
      ...(body !== undefined ? { 'Content-Type': 'application/json' } : {}),
    },
    body: body !== undefined ? JSON.stringify(body) : undefined,
    credentials: 'same-origin',
  });
  let data: any = null;
  const text = await res.text();
  try {
    data = text ? JSON.parse(text) : null;
  } catch {
    data = text;
  }
  if (!res.ok) {
    if (res.status === 401 && data?.error === 'login required') sessionGone(used);
    throw new ApiError(res.status, (data && data.error) || res.statusText, data);
  }
  return data as T;
}

export const api = {
  get: <T>(url: string) => req<T>('GET', url),
  post: <T>(url: string, body?: unknown) => req<T>('POST', url, body ?? {}),
  put: <T>(url: string, body: unknown) => req<T>('PUT', url, body),
};

export interface Stream {
  close(): void;
}

/**
 * Server-sent events read with fetch: EventSource can't send the token header.
 * Reconnects after 2 s until closed.
 */
export function openStream(
  url: string,
  events: Record<string, (data: string) => void>,
  state: { open?: () => void; lost?: () => void } = {},
): Stream {
  const abort = new AbortController();
  const dispatch = (block: string) => {
    let name = 'message';
    const data: string[] = [];
    for (const line of block.split('\n')) {
      if (line.startsWith('event: ')) name = line.slice(7);
      else if (line.startsWith('data: ')) data.push(line.slice(6));
    }
    if (data.length) events[name]?.(data.join('\n'));
  };
  (async () => {
    while (!abort.signal.aborted) {
      const used = token();
      try {
        const res = await fetch(url, { headers: headers(used), credentials: 'same-origin', signal: abort.signal, cache: 'no-store' });
        if (res.status === 401 && token() === used) return sessionGone(used);
        if (res.ok && res.body) {
          state.open?.();
          const reader = res.body.getReader();
          const decoder = new TextDecoder();
          let buffer = '';
          for (;;) {
            const { value, done } = await reader.read();
            if (done || abort.signal.aborted) break;
            const blocks = (buffer + decoder.decode(value, { stream: true })).split('\n\n');
            buffer = blocks.pop()!;
            for (const b of blocks) {
              if (abort.signal.aborted) break;
              dispatch(b);
            }
          }
        }
      } catch {
        // network trouble, or closed
      }
      if (abort.signal.aborted) return;
      state.lost?.();
      await new Promise((r) => setTimeout(r, 2000));
    }
  })();
  return { close: () => abort.abort() };
}
