const root = document.documentElement
const prefersDark = window.matchMedia?.('(prefers-color-scheme: dark)').matches

function setTheme(theme) {
  root.dataset.theme = theme
  const label = document.querySelector('[data-theme-label]')
  const dot = document.querySelector('[data-theme-dot]')
  if (label) label.textContent = theme === 'dark' ? 'Light' : 'Dark'
  if (dot) dot.textContent = theme === 'dark' ? '○' : '●'
}

function updateAuthFields() {
  const mode = document.querySelector('[data-auth-mode]')?.value || 'anonymous'
  const basic = document.querySelector('[data-auth-basic]')
  const bearer = document.querySelector('[data-auth-bearer]')
  if (basic) basic.hidden = mode !== 'basic'
  if (bearer) bearer.hidden = mode !== 'bearer'
  const username = document.querySelector('#username')
  const secret = document.querySelector('#secret')
  const token = document.querySelector('#token')
  username?.toggleAttribute('required', mode === 'basic')
  secret?.toggleAttribute('required', mode === 'basic')
  token?.toggleAttribute('required', mode === 'bearer')
  username?.toggleAttribute('disabled', mode !== 'basic')
  secret?.toggleAttribute('disabled', mode !== 'basic')
  token?.toggleAttribute('disabled', mode !== 'bearer')
}

function resetPlatformPanel() {
  const panel = document.querySelector('#platform-panel')
  if (panel) {
    panel.innerHTML = '<p class="empty-state">Inspect an image to view its available platforms.</p>'
  }
  updateDownloadButton()
}

function updateDownloadButton() {
  const button = document.querySelector('[data-download-button]')
  if (!button) return
  const platform = document.querySelector('select[name="platform"]')
  button.disabled = !platform || !platform.value
}

setTheme(prefersDark ? 'dark' : 'light')
updateAuthFields()
updateDownloadButton()

document.addEventListener('click', (event) => {
  const toggle = event.target.closest('[data-theme-toggle]')
  if (!toggle) return
  setTheme(root.dataset.theme === 'dark' ? 'light' : 'dark')
})

document.addEventListener('change', (event) => {
  if (event.target.matches('[data-auth-mode]')) updateAuthFields()
  if (event.target.matches('select[name="platform"]')) updateDownloadButton()
})

document.addEventListener('input', (event) => {
  if (!event.target.matches('#reference')) return
  const inspectButton = document.querySelector('[hx-post="/inspect"]')
  if (inspectButton) window.htmx?.trigger(inspectButton, 'htmx:abort')
  resetPlatformPanel()
})

document.addEventListener('reset', () => {
  window.setTimeout(() => {
    resetPlatformPanel()
    updateAuthFields()
  })
})

document.body.addEventListener('htmx:afterSwap', updateDownloadButton)
