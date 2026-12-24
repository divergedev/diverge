import { render, screen, waitFor } from '@/test/utils'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { Timestamp } from '@bufbuild/protobuf'
import { LogViewer } from './LogViewer'
import { environmentClient } from '@/api/client'

vi.mock('@/api/client', async (importOriginal) => {
  const mod = await importOriginal<typeof import('@/api/client')>()
  return {
    ...mod,
    environmentClient: {
      ...mod.environmentClient,
      streamLogs: vi.fn(),
    },
  }
})

const mockStreamLogs = vi.mocked(environmentClient.streamLogs)

describe('LogViewer', () => {
  beforeEach(() => {
    mockStreamLogs.mockReset()
  })

  it('skips empty keepalive frames while preserving blank log lines with pod metadata', async () => {
    const ts = Timestamp.fromDate(new Date('2026-10-10T12:00:00Z'))
    mockStreamLogs.mockImplementation(async function* () {
      yield { podName: '', containerName: '', serviceName: '', content: '', timestamp: undefined } as never
      yield { podName: 'api-0', content: 'server ready', timestamp: ts } as never
      yield { podName: 'api-0', content: '', timestamp: ts } as never
      yield { podName: '', containerName: '', serviceName: '', content: '', timestamp: undefined } as never
    })

    render(<LogViewer namespace="default" environmentName="demo-env" />)

    expect(await screen.findByText('server ready')).toBeInTheDocument()
    await waitFor(() => {
      expect(screen.getByText('2 lines')).toBeInTheDocument()
    })
  })

  it('remains in waiting state when only keepalive frames arrive', async () => {
    mockStreamLogs.mockImplementation(async function* () {
      yield { podName: '', containerName: '', serviceName: '', content: '', timestamp: undefined } as never
      yield { podName: '', containerName: '', serviceName: '', content: '', timestamp: undefined } as never
    })

    render(<LogViewer namespace="default" environmentName="demo-env" />)

    await waitFor(() => {
      expect(mockStreamLogs).toHaveBeenCalledTimes(1)
    })
    expect(screen.getByText('Waiting for logs...')).toBeInTheDocument()
    expect(screen.getByText('0 lines')).toBeInTheDocument()
  })
})
