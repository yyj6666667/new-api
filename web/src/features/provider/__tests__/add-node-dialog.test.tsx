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
import { cleanup, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'

import { AddNodeDialog } from '../components/add-node-dialog'

afterEach(cleanup)

test('creating a node provides the external deployer with the platform address and token', async () => {
  const user = userEvent.setup()
  const post = vi.spyOn(api, 'post').mockResolvedValue({
    data: {
      success: true,
      data: {
        node: { id: 42, enroll_expires_at: 1900000000 },
        enroll_token: 'dpe_contract_fixture',
      },
    },
  })
  render(
    <QueryClientProvider
      client={
        new QueryClient({ defaultOptions: { queries: { retry: false } } })
      }
    >
      <AddNodeDialog open onOpenChange={vi.fn()} />
    </QueryClientProvider>
  )
  await user.type(screen.getByLabelText('Node name'), 'external-agent')
  await user.click(screen.getByRole('button', { name: 'Add a GPU node' }))
  expect(await screen.findByText('dpe_contract_fixture')).toBeInTheDocument()
  expect(screen.getByText(window.location.origin)).toBeInTheDocument()
  expect(
    screen.getByRole('button', { name: 'Copy enrollment token' })
  ).toBeInTheDocument()
  expect(
    screen.getByRole('button', { name: 'Copy platform address' })
  ).toBeInTheDocument()
  expect(screen.getByText(/Expires at/)).toBeInTheDocument()
  expect(
    screen.queryByText(/dibu-provider join|--port|18080|18099/)
  ).not.toBeInTheDocument()
  expect(post).toHaveBeenCalledWith('/api/provider/nodes', {
    name: 'external-agent',
  })
})
