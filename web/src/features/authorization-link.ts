// Only the non-secret account ID survives a refresh. OAuth URLs stay in memory.
const pendingKey = 'h2api.pending-account'
export function pendingAccount(): string | null {
  try {
    return sessionStorage.getItem(pendingKey)
  } catch {
    return null
  }
}
export function rememberAccount(id: string | null) {
  try {
    if (id) sessionStorage.setItem(pendingKey, id)
    else sessionStorage.removeItem(pendingKey)
  } catch {
    /* Storage can be disabled by browser settings. */
  }
}
export function officialAuthorization(raw?: string): string | null {
  if (!raw) return null
  try {
    const url = new URL(raw)
    if (url.hash || url.username || url.password) return null
    const current = url.origin === 'https://mcp.higgsfield.ai' && url.pathname === '/oauth2/authorize'
    const legacy = url.origin === 'https://higgsfield.ai' && url.pathname === '/_clerk/oauth/authorize'
    return current || legacy ? url.href : null
  } catch {
    return null
  }
}
