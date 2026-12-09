import assert from 'node:assert/strict'
import test from 'node:test'
import { officialAuthorization } from '../src/features/authorization-link.ts'

test('preserves a worker-issued authorization URL, including its query', () => {
  const query = 'client_id=test&redirect_uri=http%3A%2F%2Flocalhost%3A8766%2Fcallback&state=test-state'
  for (const endpoint of [
    'https://mcp.higgsfield.ai/oauth2/authorize',
    'https://higgsfield.ai/_clerk/oauth/authorize',
  ]) {
    const link = endpoint + '?' + query
    assert.equal(officialAuthorization(link), link)
  }
})

test('rejects links outside the two exact authorization endpoints', () => {
  for (const link of [
    'https://higgsfield.ai/oauth2/authorize',
    'https://mcp.higgsfield.ai/_clerk/oauth/authorize',
    'https://mcp.higgsfield.ai.example.org/oauth2/authorize',
    'http://mcp.higgsfield.ai/oauth2/authorize',
    'https://mcp.higgsfield.ai:8443/oauth2/authorize',
    'https://user@mcp.higgsfield.ai/oauth2/authorize',
    'https://mcp.higgsfield.ai/oauth2/authorize#fragment',
  ]) assert.equal(officialAuthorization(link), null)
})
