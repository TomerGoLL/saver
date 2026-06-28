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
  document.querySelector('#username')?.toggleAttribute('required', mode === 'basic')
  document.querySelector('#secret')?.toggleAttribute('required', mode === 'basic')
  document.querySelector('#token')?.toggleAttribute('required', mode === 'bearer')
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

document.addEventListener('reset', () => {
  window.setTimeout(() => {
    const panel = document.querySelector('#platform-panel')
    if (panel) {
      panel.innerHTML = '<p class="empty-state">Inspect an image to view its available platforms.</p>'
    }
    updateAuthFields()
    updateDownloadButton()
  })
})

document.body.addEventListener('htmx:afterSwap', updateDownloadButton)
