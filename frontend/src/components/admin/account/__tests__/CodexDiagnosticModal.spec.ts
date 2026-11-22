import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { createI18n } from 'vue-i18n'
import CodexDiagnosticModal from '../CodexDiagnosticModal.vue'
import CodexDiagnosticModelPicker from '../CodexDiagnosticModelPicker.vue'
import Select from '@/components/common/Select.vue'
import enAccounts from '@/i18n/locales/en/admin/accounts'
import type { Account } from '@/types'

const { fingerprint, ownKeys, diagnose } = vi.hoisted(() => ({
  fingerprint: vi.fn(), ownKeys: vi.fn(), diagnose: vi.fn()
}))
vi.mock('@/api/admin/codexDiagnostic', () => ({ fingerprint, ownKeys, diagnose }))

async function setup() {
  const wrapper = mount(CodexDiagnosticModal, {
    props: { show: true, account: { id: 19, name: 'GPT Account', type: 'oauth', platform: 'openai' } as Account },
    global: {
      plugins: [createI18n({ legacy: false, locale: 'en', messages: { en: { admin: enAccounts } } })],
      stubs: { Teleport: true, Select: true, Icon: true }
    }
  })
  await flushPromises()
  const select = wrapper.getComponent(Select)
  expect(select.props('options').map(option => option.value)).toEqual([null, 4])
  select.vm.$emit('update:modelValue', 4)
  wrapper.getComponent(CodexDiagnosticModelPicker).vm.$emit('update:modelValue', ['gpt-5.5', 'gpt-5.4'])
  await nextTick()
  return wrapper
}

describe('Codex diagnostic modal', () => {
  beforeEach(() => {
    vi.resetAllMocks()
    fingerprint.mockResolvedValue({ commit: 'abc123', models: ['gpt-5.5', 'gpt-5.4'] })
    ownKeys.mockResolvedValue([
      { id: 4, name: 'Billing Key', status: 'active', quota: 0, group: { platform: 'openai' } },
      { id: 5, name: 'Other Key', status: 'active', quota: 0, group: { platform: 'anthropic' } }
    ])
  })

  it('submits models one at a time with the selected key', async () => {
    let finishFirst!: (value: unknown) => void
    diagnose.mockImplementationOnce(() => new Promise(resolve => { finishFirst = resolve }))
      .mockResolvedValueOnce({ items: [{ model: 'gpt-5.4', status: 'failed' }], canceled: false })
    const wrapper = await setup()
    try {
      await wrapper.get('[data-action="start"]').trigger('click')
      expect(diagnose).toHaveBeenCalledTimes(1)
      expect(diagnose).toHaveBeenNthCalledWith(1, 19, 4, ['gpt-5.5'], expect.any(AbortSignal))
      finishFirst({ items: [{ model: 'gpt-5.5', status: 'normal' }], canceled: false })
      await flushPromises()
      expect(diagnose).toHaveBeenNthCalledWith(2, 19, 4, ['gpt-5.4'], expect.any(AbortSignal))
      expect(wrapper.find('[data-action="retest"]').exists()).toBe(true)
      expect(wrapper.text()).toContain('Billing Key')
    } finally {
      wrapper.unmount()
    }
  })

  it('aborts the current response and does not start remaining models', async () => {
    diagnose.mockImplementationOnce((_id, _key, _model, signal: AbortSignal) => new Promise((_resolve, reject) => {
      signal.addEventListener('abort', () => reject(new Error('cancelled')), { once: true })
    }))
    const wrapper = await setup()
    try {
      await wrapper.get('[data-action="start"]').trigger('click')
      await wrapper.get('[data-action="cancel"]').trigger('click')
      await flushPromises()
      expect(diagnose).toHaveBeenCalledTimes(1)
      expect(diagnose.mock.calls[0][3].aborted).toBe(true)
      expect(wrapper.find('[data-action="retest"]').exists()).toBe(true)
    } finally {
      wrapper.unmount()
    }
  })
})
