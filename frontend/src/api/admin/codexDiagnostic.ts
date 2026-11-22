import { apiClient } from '../client'
import { list as listKeys } from '../keys'
import type { ApiKey } from '@/types'

export interface DiagnosticResult {
  model: string
  status: 'normal' | 'degraded' | 'uncertain' | 'failed'
  reason?: string
  predicted_model?: string
  probability?: number
  parsed_number_count?: number
  http_status?: number
  gateway_error_code?: string
}

export async function fingerprint(): Promise<{ commit: string; models: string[] }> {
  const { data } = await apiClient.get('/admin/accounts/codex-diagnostic/models')
  return data
}

export async function diagnose(id: number, apiKeyID: number, models: string[], signal?: AbortSignal): Promise<{ items: DiagnosticResult[]; canceled: boolean }> {
  const { data } = await apiClient.post(`/admin/accounts/${id}/codex-diagnostic`, { api_key_id: apiKeyID, models }, { timeout: 180_000, signal })
  return data
}

export async function ownKeys(): Promise<ApiKey[]> {
  const keys: ApiKey[] = []
  for (let page = 1; ; page++) {
    const { items, total } = await listKeys(page, 100, { status: 'active' })
    keys.push(...items)
    if (keys.length >= total || !items.length) return keys
  }
}
