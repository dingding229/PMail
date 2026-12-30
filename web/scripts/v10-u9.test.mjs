import assert from 'node:assert/strict'
import path from 'node:path'
import test from 'node:test'
import { build } from 'esbuild'
import { Window } from 'happy-dom'

const root = path.resolve(import.meta.dirname, '..')
const win = new Window({
  url: 'http://localhost:5173/',
  settings: { disableJavaScriptFileLoading: true, disableCSSFileLoading: true, disableIframePageLoading: true },
})
for (const name of [
  'document',
  'HTMLElement',
  'Element',
  'Node',
  'NodeFilter',
  'HTMLInputElement',
  'HTMLFormElement',
  'HTMLSelectElement',
  'HTMLButtonElement',
  'HTMLDivElement',
  'DocumentFragment',
  'SVGElement',
  'DOMParser',
  'Text',
  'Comment',
  'MutationObserver',
  'getComputedStyle',
  'requestAnimationFrame',
  'cancelAnimationFrame',
  'Event',
  'CustomEvent',
  'MouseEvent',
  'KeyboardEvent',
]) {
  if (win[name]) {
    globalThis[name] =
      typeof win[name] === 'function' && !/^[A-Z]/.test(name) ? win[name].bind(win) : win[name]
  }
}
globalThis.window = win
globalThis.IS_REACT_ACT_ENVIRONMENT = true
test.after(async () => { await win.happyDOM.close() })

const bundle = await build({
  stdin: {
    resolveDir: root,
    loader: 'tsx',
    contents: `
      import { act } from 'react'
      import { createRoot } from 'react-dom/client'
      import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
      import i18n from './src/i18n'
      import en from './src/i18n/locales/en'
      import { MailTlsStatusCard } from './src/features/admin/MailTlsStatusCard'
      import { processEmailHtml } from './src/features/mail/emailHtml'

      i18n.addResourceBundle('en', 'translation', en, true, true)

      export {
        act,
        createRoot,
        QueryClient,
        QueryClientProvider,
        i18n,
        MailTlsStatusCard,
        processEmailHtml,
      }
    `,
  },
  bundle: true,
  format: 'esm',
  platform: 'node',
  jsx: 'automatic',
  write: false,
  alias: { '@': path.join(root, 'src') },
  plugins: [{
    name: 'native-react-act',
    setup(plugin) {
      plugin.onResolve({ filter: /^react$/ }, () => ({ path: 'react', namespace: 'native-react' }))
      plugin.onLoad({ filter: /.*/, namespace: 'native-react' }, () => ({
        contents: `const { createRequire } = require('node:module'); module.exports = createRequire(${JSON.stringify(import.meta.url)})('react');`,
        loader: 'js',
      }))
    },
  }],
  banner: { js: `import { createRequire } from 'node:module'; const require = createRequire(${JSON.stringify(import.meta.url)});` },
})

const mod = await import(`data:text/javascript;base64,${Buffer.from(bundle.outputFiles[0].text).toString('base64')}`)
const React = (await import('node:module')).createRequire(import.meta.url)('react')

function jsonResponse(body, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })
}

async function flushUi(check, timeoutMs = 1500) {
  const start = Date.now()
  while (Date.now() - start < timeoutMs) {
    await mod.act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })
    if (check()) return
  }
}

test('MailTlsStatusCard renders ok state with expiry date, remaining days, and covered hostnames', async (t) => {
  await mod.i18n.changeLanguage('zh-CN')
  const prevFetch = globalThis.fetch
  const futureDate = new Date(Date.now() + 45 * 86400_000).toISOString()
  globalThis.fetch = async (url) => {
    if (String(url).includes('/api/admin/tls-status')) {
      return jsonResponse({
        errorNo: 0,
        errorMsg: '',
        data: {
          mode: 'auto_http',
          state: 'ok',
          names: ['imap.example.com', 'smtp.example.com'],
          not_after: futureDate,
          failed: [],
          checked_at: '2026-12-31T00:00:00Z',
          next_retry_at: null,
        },
      })
    }
    return jsonResponse({ errorNo: 0, errorMsg: '', data: null })
  }
  t.after(() => { globalThis.fetch = prevFetch })

  const host = win.document.createElement('div')
  win.document.body.append(host)
  const qc = new mod.QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  const rootNode = mod.createRoot(host)
  t.after(async () => {
    await mod.act(async () => rootNode.unmount())
    qc.clear()
    host.remove()
  })

  await mod.act(async () => {
    rootNode.render(
      React.createElement(
        mod.QueryClientProvider,
        { client: qc },
        React.createElement(mod.MailTlsStatusCard),
      ),
    )
  })
  await flushUi(() => (host.textContent || '').includes('imap.example.com'))

  const text = host.textContent || ''
  assert.equal(host.querySelector('[data-tls-card="true"]')?.getAttribute('data-tls-state'), 'ok')
  assert.match(text, /正常/)
  assert.match(text, /imap\.example\.com/)
  assert.match(text, /smtp\.example\.com/)
  assert.match(text, /剩余 \d+ 天/)
  assert.doesNotMatch(text, /下次重试时间/)
})

test('MailTlsStatusCard renders partial state with actionable reasons and plain-text detail escaping', async (t) => {
  await mod.i18n.changeLanguage('zh-CN')
  const prevFetch = globalThis.fetch
  globalThis.fetch = async (url) => {
    if (String(url).includes('/api/admin/tls-status')) {
      return jsonResponse({
        errorNo: 0,
        errorMsg: '',
        data: {
          mode: 'auto_http',
          state: 'partial',
          names: ['imap.example.com'],
          not_after: '2027-02-21T22:38:57Z',
          failed: [
            { name: 'imap.example.net', reason: 'http_challenge', detail: '404' },
            { name: 'mail.example.org', reason: 'dns', detail: 'wrong ip' },
            { name: 'mx.example.dev', reason: 'rate_limited', detail: '429' },
            { name: 'other.example.io', reason: 'other', detail: '<script>alert(1)</script> 上游错误详情' },
          ],
          checked_at: '2026-12-31T00:00:00Z',
          next_retry_at: '2026-12-31T06:00:00Z',
        },
      })
    }
    return jsonResponse({ errorNo: 0, errorMsg: '', data: null })
  }
  t.after(() => { globalThis.fetch = prevFetch })

  const host = win.document.createElement('div')
  win.document.body.append(host)
  const qc = new mod.QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  const rootNode = mod.createRoot(host)
  t.after(async () => {
    await mod.act(async () => rootNode.unmount())
    qc.clear()
    host.remove()
  })

  await mod.act(async () => {
    rootNode.render(
      React.createElement(
        mod.QueryClientProvider,
        { client: qc },
        React.createElement(mod.MailTlsStatusCard),
      ),
    )
  })
  await flushUi(() => (host.textContent || '').includes('imap.example.net'))

  const text = host.textContent || ''
  assert.equal(host.querySelector('[data-tls-card="true"]')?.getAttribute('data-tls-state'), 'partial')
  assert.match(text, /部分失败/)
  assert.match(text, /反向代理中为该主机名添加代理，转发到 PMail 的 80 端口/)
  assert.match(text, /域名没有指向本服务器，或开启了 CDN 代理/)
  assert.match(text, /证书机构暂时限制申请，会自动重试/)
  assert.match(text, /<script>alert\(1\)<\/script> 上游错误详情/)
  assert.equal(host.querySelector('script'), null, 'detail must be rendered strictly as plain text')
  assert.match(text, /下次重试时间/)
})

test('MailTlsStatusCard handles disabled state with null timestamps and recovers from API error on retry', async (t) => {
  await mod.i18n.changeLanguage('zh-CN')
  const prevFetch = globalThis.fetch
  let calls = 0
  globalThis.fetch = async (url) => {
    if (String(url).includes('/api/admin/tls-status')) {
      calls += 1
      if (calls === 1) {
        return jsonResponse({ errorNo: 100, errorMsg: 'server error', data: null }, 500)
      }
      return jsonResponse({
        errorNo: 0,
        errorMsg: '',
        data: {
          mode: 'disabled',
          state: 'disabled',
          names: null,
          not_after: null,
          failed: null,
          checked_at: null,
          next_retry_at: null,
        },
      })
    }
    return jsonResponse({ errorNo: 0, errorMsg: '', data: null })
  }
  t.after(() => { globalThis.fetch = prevFetch })

  const host = win.document.createElement('div')
  win.document.body.append(host)
  const qc = new mod.QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  const rootNode = mod.createRoot(host)
  t.after(async () => {
    await mod.act(async () => rootNode.unmount())
    qc.clear()
    host.remove()
  })

  await mod.act(async () => {
    rootNode.render(
      React.createElement(
        mod.QueryClientProvider,
        { client: qc },
        React.createElement(mod.MailTlsStatusCard),
      ),
    )
  })
  await flushUi(() => (host.textContent || '').includes('加载邮件证书状态失败'))
  assert.match(host.textContent || '', /加载邮件证书状态失败/)

  const retryBtn = Array.from(host.querySelectorAll('button')).find((b) =>
    (b.textContent || '').includes('重试'),
  )
  assert.ok(retryBtn, 'retry button should appear inside card on error')
  await mod.act(async () => {
    retryBtn.click()
  })
  await flushUi(() => (host.textContent || '').includes('当前未启用邮件 TLS 证书自动管理'))
  assert.equal(host.querySelector('[data-tls-card="true"]')?.getAttribute('data-tls-state'), 'disabled')
  assert.match(host.textContent || '', /未启用/)
})

test('processEmailHtml with DOMPurify 3.5+ preserves style, inline images, and quotes while blocking external images', () => {
  const sampleHtml = `
    <style>.card { color: #123456; background: url("https://tracker.example.com/bg.png"); }</style>
    <div class="card">
      <p>Hello</p>
      <img src="https://evil.example.com/banner.png" width="400" height="200" />
      <img src="data:image/png;base64,iVBORw0KGgo=" alt="inline" />
      <blockquote>Quoted message</blockquote>
    </div>
  `
  const res = mod.processEmailHtml(
    sampleHtml,
    42,
    'tok',
    false,
    'Blocked',
    'External image blocked',
  )
  assert.equal(res.hasExternalImages, true)
  assert.match(res.bodyHtml, /<style>[\s\S]*color:\s*#123456[\s\S]*<\/style>/, '<style> should be preserved')
  assert.doesNotMatch(res.bodyHtml, /tracker\.example\.com/, 'external CSS url must be blocked')
  assert.doesNotMatch(res.bodyHtml, /evil\.example\.com/, 'external img src must be blocked')
  assert.match(res.bodyHtml, /data:image\/png;base64,iVBORw0KGgo=/, 'inline data:image should be preserved')
  assert.match(res.bodyHtml, /<blockquote>Quoted message<\/blockquote>/, 'quoted content should be preserved')
})

test('i18next 26+ supports language switching, interpolation, and pluralization', async (t) => {
  const prevLang = mod.i18n.language
  t.after(async () => { await mod.i18n.changeLanguage(prevLang) })

  await mod.i18n.changeLanguage('zh-CN')
  assert.equal(mod.i18n.t('admin.tls.daysRemaining', { days: 12 }), '剩余 12 天')
  assert.equal(mod.i18n.t('mail.searchPlaceholderMobile'), '搜索主题、正文、发件人、收件人、抄送')

  await mod.i18n.changeLanguage('en')
  assert.equal(mod.i18n.t('admin.tls.daysRemaining', { days: 12 }), '12 days left')
  assert.equal(mod.i18n.t('mail.searchPlaceholderMobile'), 'Search subject, body, from, to, CC…')
  // Verify pluralization with a temporary plural resource
  mod.i18n.addResource('en', 'translation', '__v10u9Plural_one', '{{count}} item')
  mod.i18n.addResource('en', 'translation', '__v10u9Plural_other', '{{count}} items')
  assert.equal(mod.i18n.t('__v10u9Plural', { count: 1 }), '1 item')
  assert.equal(mod.i18n.t('__v10u9Plural', { count: 3 }), '3 items')
})
