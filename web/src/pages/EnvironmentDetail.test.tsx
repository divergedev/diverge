import { render, screen, waitFor, fireEvent } from '@/test/utils'
import { server } from '@/test/mocks/server'
import { http, HttpResponse } from 'msw'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import EnvironmentDetail from './EnvironmentDetail'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { ThemeProvider } from '@/components/ThemeProvider'
import { AuthProvider } from '@/hooks/useAuth'
import { MemoryRouter } from 'react-router-dom'
import { render as rtlRender } from '@testing-library/react'

// Mock useParams since the test render wrapper provides MemoryRouter at root "/"
vi.mock('react-router-dom', async (importOriginal) => {
  const mod = await importOriginal<typeof import('react-router-dom')>()
  return {
    ...mod,
    useParams: () => ({ namespace: 'default', name: 'test-env' }),
  }
})

const mockEnv = {
  environment: {
    name: 'test-env',
    namespace: 'default',
    spec: {
      source: { branch: 'feature/test', provider: 'github', project: 'org/repo' },
    },
    status: {
      phase: 'Ready',
      url: 'https://test-env.preview.example.com',
      conditions: [{ type: 'Ready', status: 'True' }],
    },
  },
}

// Use a fresh QueryClient per test to avoid cross-test cache pollution
function renderPage() {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return rtlRender(
    <MemoryRouter>
      <QueryClientProvider client={queryClient}>
        <ThemeProvider defaultTheme="dark">
          <AuthProvider>
            <EnvironmentDetail />
          </AuthProvider>
        </ThemeProvider>
      </QueryClientProvider>
    </MemoryRouter>,
  )
}

describe('EnvironmentDetail', () => {
  it('renders environment details with status', async () => {
    server.use(
      http.post('*/diverge.v1alpha1.EnvironmentService/GetEnvironment', () =>
        HttpResponse.json(mockEnv),
      ),
      http.post('*/diverge.v1alpha1.EnvironmentService/ListHookJobs', () =>
        HttpResponse.json({ jobs: [] }),
      ),
    )

    renderPage()

    expect(await screen.findByText('test-env')).toBeInTheDocument()
    // "Ready" appears in both status badge and conditions — use getAllByText
    const readyBadges = screen.getAllByText('Ready')
    expect(readyBadges.length).toBeGreaterThanOrEqual(1)
  })

  it('shows failure banner when hooks have failed', async () => {
    server.use(
      http.post('*/diverge.v1alpha1.EnvironmentService/GetEnvironment', () =>
        HttpResponse.json(mockEnv),
      ),
      http.post('*/diverge.v1alpha1.EnvironmentService/ListHookJobs', () =>
        HttpResponse.json({
          jobs: [
            { name: 'hook-migration-abc', type: 'migration', phase: 'Failed', message: 'exit 1', durationSeconds: 3 },
          ],
        }),
      ),
    )

    renderPage()

    expect(await screen.findByText(/1 hook failed/i)).toBeInTheDocument()
    expect(screen.getByText(/View Hooks tab/)).toBeInTheDocument()
  })

  it('deep links to hooks tab from failure banner', async () => {
    server.use(
      http.post('*/diverge.v1alpha1.EnvironmentService/GetEnvironment', () =>
        HttpResponse.json(mockEnv),
      ),
      http.post('*/diverge.v1alpha1.EnvironmentService/ListHookJobs', () =>
        HttpResponse.json({
          jobs: [
            { name: 'hook-migration-abc', type: 'migration', phase: 'Failed', message: 'fail', durationSeconds: 1 },
          ],
        }),
      ),
    )

    renderPage()

    const link = await screen.findByText(/View Hooks tab/)
    fireEvent.click(link)

    await waitFor(() => {
      expect(screen.getByText('Hook Jobs')).toBeInTheDocument()
    })
  })

  it('shows badge count on hooks tab trigger', async () => {
    server.use(
      http.post('*/diverge.v1alpha1.EnvironmentService/GetEnvironment', () =>
        HttpResponse.json(mockEnv),
      ),
      http.post('*/diverge.v1alpha1.EnvironmentService/ListHookJobs', () =>
        HttpResponse.json({
          jobs: [
            { name: 'hook-a', type: 'migration', phase: 'Failed', message: '', durationSeconds: 0 },
            { name: 'hook-b', type: 'postdeploy', phase: 'Failed', message: '', durationSeconds: 0 },
          ],
        }),
      ),
    )

    renderPage()

    expect(await screen.findByText('2')).toBeInTheDocument()
  })

  it('does not show failure banner when all hooks succeed', async () => {
    server.use(
      http.post('*/diverge.v1alpha1.EnvironmentService/GetEnvironment', () =>
        HttpResponse.json(mockEnv),
      ),
      http.post('*/diverge.v1alpha1.EnvironmentService/ListHookJobs', () =>
        HttpResponse.json({
          jobs: [
            { name: 'hook-ok', type: 'migration', phase: 'Succeeded', message: '', durationSeconds: 5 },
          ],
        }),
      ),
    )

    renderPage()

    await screen.findByText('test-env')
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('renders features tab trigger and displays flags when clicked', async () => {
    const envWithFlags = {
      environment: {
        ...mockEnv.environment,
        spec: {
          ...mockEnv.environment.spec,
          features: {
            provider: 'flipt',
            overrides: {
              beta_mode: 'true',
            },
          },
        },
      },
    }

    server.use(
      http.post('*/diverge.v1alpha1.EnvironmentService/GetEnvironment', () =>
        HttpResponse.json(envWithFlags),
      ),
      http.post('*/diverge.v1alpha1.EnvironmentService/ListHookJobs', () =>
        HttpResponse.json({ jobs: [] }),
      ),
    )

    renderPage()

    const featuresTabTrigger = await screen.findByRole('tab', { name: /features/i })
    expect(featuresTabTrigger).toBeInTheDocument()
    expect(screen.getByText('1')).toBeInTheDocument() // count badge

    fireEvent.click(featuresTabTrigger)

    await waitFor(() => {
      expect(screen.getByText('Flipt Feature Flags')).toBeInTheDocument()
      expect(screen.getByText('beta_mode')).toBeInTheDocument()
    })
  })

  it('displays FinOps estimated cost and copies magic preview link', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.assign(navigator, { clipboard: { writeText } })

    server.use(
      http.post('*/diverge.v1alpha1.EnvironmentService/GetEnvironment', () =>
        HttpResponse.json(mockEnv),
      ),
      http.post('*/diverge.v1alpha1.EnvironmentService/ListHookJobs', () =>
        HttpResponse.json({ jobs: [] }),
      ),
    )

    renderPage()

    expect(await screen.findByText('Estimated Cost')).toBeInTheDocument()
    expect(screen.getByText('$0.012/hr')).toBeInTheDocument()
    expect(screen.getByText('Hibernation')).toBeInTheDocument()
    expect(screen.getByText('Active')).toBeInTheDocument()

    const magicBtn = screen.getByRole('button', { name: 'Copy magic link' })
    fireEvent.click(magicBtn)

    expect(writeText).toHaveBeenCalledWith('https://test-env.preview.example.com/?_diverge_env=test-env')
    expect(await screen.findByRole('status')).toHaveTextContent('Magic preview link copied to clipboard')
  })

  it('toggles hibernation state via UpdateEnvironment', async () => {
    let updatedAnnotations: Record<string, string> = {}
    let receivedPaths: string[] = []

    server.use(
      http.post('*/diverge.v1alpha1.EnvironmentService/GetEnvironment', () =>
        HttpResponse.json({
          environment: {
            ...mockEnv.environment,
            annotations: updatedAnnotations,
          },
        }),
      ),
      http.post('*/diverge.v1alpha1.EnvironmentService/ListHookJobs', () =>
        HttpResponse.json({ jobs: [] }),
      ),
      http.post('*/diverge.v1alpha1.EnvironmentService/UpdateEnvironment', async ({ request }) => {
        const body = (await request.json()) as {
          environment?: { annotations?: Record<string, string> }
          updateMask?: string | { paths?: string[] }
        }
        updatedAnnotations = body.environment?.annotations ?? {}
        if (typeof body.updateMask === 'string') {
          receivedPaths = body.updateMask.split(',')
        } else {
          receivedPaths = body.updateMask?.paths ?? []
        }
        return HttpResponse.json({
          environment: {
            ...mockEnv.environment,
            annotations: updatedAnnotations,
          },
        })
      }),
    )

    renderPage()

    const hibernateBtn = await screen.findByRole('button', { name: 'Hibernate environment' })
    fireEvent.click(hibernateBtn)

    await waitFor(() => {
      expect(updatedAnnotations['divergedev.com/hibernated']).toBe('true')
      expect(receivedPaths).toContain('annotations')
      expect(screen.getByRole('button', { name: 'Wake environment' })).toBeInTheDocument()
      expect(screen.getByText('Hibernated (0 replicas)')).toBeInTheDocument()
      expect(screen.getByText('$0.000/hr')).toBeInTheDocument()
    })
  })

  it('renders drift warning banner and Isolation & Data Prefixes card when drifted and isolated', async () => {
    let updatedAnnotations: Record<string, string> = {
      'divergedev.com/baseline-fingerprint': 'sha256:abc123def456',
      'divergedev.com/drift-policy': 'warn',
    }

    server.use(
      http.post('*/diverge.v1alpha1.EnvironmentService/GetEnvironment', () =>
        HttpResponse.json({
          environment: {
            ...mockEnv.environment,
            annotations: updatedAnnotations,
            spec: {
              ...mockEnv.environment.spec,
              database: { mode: 'schema' },
              routing: {
                asyncRoutes: [{ protocol: 'redis', target: 'cache' }],
              },
            },
            status: {
              ...mockEnv.environment.status,
              databaseProvider: 'schema',
              asyncEnvVars: {
                DIVERGE_REDIS_PREFIX: 'diverge:test-env:',
              },
              conditions: [
                { type: 'Ready', status: 'True' },
                {
                  type: 'BaselineDriftDetected',
                  status: 'True',
                  message: 'Baseline configuration changed (sha256:old -> sha256:new)',
                },
              ],
            },
          },
        }),
      ),
      http.post('*/diverge.v1alpha1.EnvironmentService/ListHookJobs', () =>
        HttpResponse.json({ jobs: [] }),
      ),
      http.post('*/diverge.v1alpha1.EnvironmentService/UpdateEnvironment', async ({ request }) => {
        const body = (await request.json()) as {
          environment?: { annotations?: Record<string, string> }
        }
        updatedAnnotations = body.environment?.annotations ?? {}
        return HttpResponse.json({
          environment: {
            ...mockEnv.environment,
            annotations: updatedAnnotations,
          },
        })
      }),
    )

    renderPage()

    expect(await screen.findByText(/Baseline Drift Detected:/i)).toBeInTheDocument()
    expect(screen.getByText('sha256:abc123def456')).toBeInTheDocument()
    expect(screen.getByText('Isolation & Data Prefixes')).toBeInTheDocument()
    expect(screen.getByText('DIVERGE_REDIS_PREFIX')).toBeInTheDocument()
    expect(screen.getByText('diverge:test-env:')).toBeInTheDocument()

    const syncBtn = screen.getByRole('button', { name: 'Sync with Baseline' })
    fireEvent.click(syncBtn)

    await waitFor(() => {
      expect(updatedAnnotations['divergedev.com/drift-policy']).toBe('sync')
    })
  })

  it('renders federated spoke Target Cluster badge and Details row', async () => {
    server.use(
      http.post('*/diverge.v1alpha1.EnvironmentService/GetEnvironment', () =>
        HttpResponse.json({
          environment: {
            ...mockEnv.environment,
            spec: {
              ...mockEnv.environment.spec,
              deploy: {
                clusterRef: {
                  name: 'us-west-burst',
                  kubeconfigSecretRef: { name: 'spoke-west-kubeconfig' },
                },
              },
            },
            status: {
              ...mockEnv.environment.status,
              targetCluster: 'us-west-burst',
            },
          },
        }),
      ),
      http.post('*/diverge.v1alpha1.EnvironmentService/ListHookJobs', () =>
        HttpResponse.json({ jobs: [] }),
      ),
    )

    renderPage()

    expect(await screen.findByText('Target Cluster')).toBeInTheDocument()
    expect(screen.getAllByText('us-west-burst').length).toBeGreaterThanOrEqual(2)
  })

  it('extends TTL via ExtendTTL with protobuf Duration JSON', async () => {
    let extendBody: Record<string, unknown> | undefined

    server.use(
      http.post('*/diverge.v1alpha1.EnvironmentService/GetEnvironment', () =>
        HttpResponse.json(mockEnv),
      ),
      http.post('*/diverge.v1alpha1.EnvironmentService/ListHookJobs', () =>
        HttpResponse.json({ jobs: [] }),
      ),
      http.post('*/diverge.v1alpha1.EnvironmentService/ExtendTTL', async ({ request }) => {
        extendBody = (await request.json()) as Record<string, unknown>
        return HttpResponse.json(mockEnv)
      }),
    )

    renderPage()

    const extendTtlBtn = await screen.findByRole('button', { name: 'Extend TTL' })
    fireEvent.click(extendTtlBtn)

    const confirmBtn = await screen.findByRole('button', { name: 'Extend', hidden: true })
    fireEvent.click(confirmBtn)

    await waitFor(() => {
      expect(extendBody).toEqual({
        namespace: 'default',
        name: 'test-env',
        extendBy: '3600s',
      })
    })
    expect(await screen.findByRole('status')).toHaveTextContent('TTL extended by 1 hour')
  })
})
