/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, renderHook } from '@testing-library/react'
import type { ReactNode } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { useAuthStore } from '@/stores/auth-store'

import { useTopNavLinks } from '../use-top-nav-links'

beforeEach(() => {
  vi.stubGlobal('localStorage', {
    getItem: () => null,
    setItem: () => undefined,
    removeItem: () => undefined,
  })
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  useAuthStore.getState().auth.reset()
})

function topNavLinks() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  client.setQueryData(['status'], {})
  function Wrapper(props: { children: ReactNode }) {
    return (
      <QueryClientProvider client={client}>
        {props.children}
      </QueryClientProvider>
    )
  }
  return renderHook(() => useTopNavLinks(), { wrapper: Wrapper }).result.current
}

describe('useTopNavLinks supply entry', () => {
  it('signed-out visitor sees Supply before Docs and is asked to sign in', () => {
    const links = topNavLinks()
    const titles = links.map((link) => link.title)
    const supply = links.find((link) => link.href === '/provider')
    expect(supply).toMatchObject({ title: 'Supply', requiresAuth: true })
    expect(titles.indexOf('Supply')).toBe(titles.indexOf('Docs') - 1)
  })

  it('signed-in user opens the provider page directly', () => {
    useAuthStore.getState().auth.setUser({ id: 1, username: 'alice', role: 1 })
    const supply = topNavLinks().find((link) => link.href === '/provider')
    expect(supply?.requiresAuth).toBe(false)
  })
})
