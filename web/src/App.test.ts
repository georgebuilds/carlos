import { flushPromises, shallowMount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import { expect, it, vi } from 'vitest'
import App from './App.vue'
import { useConnectionStore } from '@/stores/connection'
import { useGroupsStore } from '@/stores/groups'
import { useThreadsStore } from '@/stores/threads'
import { useTranscriptStore } from '@/stores/transcript'
import type { ThreadSummary } from '@/api/types'

function thread(id: string): ThreadSummary {
  return {
    id,
    title: id,
    model: '',
    state: 'awaiting_input',
    attached: true,
    created_at: '',
    updated_at: '',
    preview: '',
    user_msgs: 0,
    frame: '',
    backend: 'carlos',
    capabilities: {},
  }
}

it('does not open a background stream when a previous selection finishes loading', async () => {
  setActivePinia(createPinia())
  const threads = useThreadsStore()
  const transcript = useTranscriptStore()
  threads.threads = [thread('first'), thread('second')]
  threads.setActive('first')
  vi.spyOn(useConnectionStore(), 'loadMeta').mockResolvedValue()
  vi.spyOn(useGroupsStore(), 'refresh').mockResolvedValue()
  vi.spyOn(threads, 'poll').mockResolvedValue()
  vi.spyOn(threads, 'loadChildren').mockResolvedValue()
  const startStream = vi.spyOn(transcript, 'startStream').mockImplementation(() => {})
  let finishFirst!: () => void
  const firstBackfill = new Promise<void>((resolve) => { finishFirst = resolve })
  vi.spyOn(transcript, 'backfill').mockImplementation((id) =>
    id === 'first' ? firstBackfill : Promise.resolve(),
  )

  const app = shallowMount(App)
  try {
    threads.setActive('second')
    await nextTick()
    await flushPromises()
    finishFirst()
    await flushPromises()
    expect(startStream.mock.calls.map(([id]) => id)).toEqual(['second'])
  } finally {
    app.unmount()
  }
})
