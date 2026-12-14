import './app.css';
import { mount } from 'svelte';
import App from './App.svelte';
import { app } from './lib/store.svelte';
import { api, setToken, token } from './lib/api';

async function start() {
  // The page says which screen to start with; the data comes from the API, which
  // wants the token. (In dev, vite serves the page without that block.)
  let page: any = null;
  try {
    const el = document.getElementById('init');
    if (el?.textContent) page = JSON.parse(el.textContent);
  } catch {
    /* fall through to fetching */
  }
  if (page && !page.authEnabled) setToken('');
  let init: any = page || { auth: false };
  if (!page || !page.authEnabled || (!page.setup && token())) {
    try {
      init = await api.get('/api/init');
    } catch {
      /* not logged in (a stale token also reloads the page) */
    }
  }
  app.load(init);
  mount(App, { target: document.getElementById('app')! });
}

start();
