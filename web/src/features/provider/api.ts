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
import { api } from '@/lib/api'
import { requireServerSuccess } from '@/lib/server-error-message'

import type {
  CreatedProviderNode,
  Page,
  ProviderEarnersOverview,
  ProviderEarning,
  ProviderEarningSummary,
  ProviderNodeScope,
  ProviderOverview,
} from './types'

type ApiResponse<T> = { success: boolean; message?: string; data: T }

const BASE: Record<ProviderNodeScope, string> = {
  own: '/api/provider/nodes',
  admin: '/api/provider/admin/nodes',
}

export async function listProviderNodes(
  scope: ProviderNodeScope,
  page: number,
  pageSize: number
): Promise<ProviderOverview> {
  const res = await api.get<ApiResponse<ProviderOverview>>(
    `${BASE[scope]}?p=${page}&page_size=${pageSize}`
  )
  return requireServerSuccess(res.data).data
}

export async function createProviderNode(
  name: string
): Promise<CreatedProviderNode> {
  const res = await api.post<ApiResponse<CreatedProviderNode>>(BASE.own, {
    name,
  })
  return requireServerSuccess(res.data).data
}

export async function revokeProviderNode(
  scope: ProviderNodeScope,
  id: number
): Promise<void> {
  const res =
    scope === 'own'
      ? await api.delete<ApiResponse<null>>(`${BASE.own}/${id}`)
      : await api.post<ApiResponse<null>>(`${BASE.admin}/${id}/revoke`)
  requireServerSuccess(res.data)
}

export async function approveProviderNode(id: number): Promise<void> {
  const res = await api.post<ApiResponse<null>>(`${BASE.admin}/${id}/approve`)
  requireServerSuccess(res.data)
}

export async function getProviderEarningSummary(
  since: number
): Promise<ProviderEarningSummary> {
  const res = await api.get<ApiResponse<ProviderEarningSummary>>(
    `/api/provider/earnings/summary?since=${since}`
  )
  return requireServerSuccess(res.data).data
}

export async function listProviderEarnings(
  scope: ProviderNodeScope,
  page: number,
  pageSize: number
): Promise<Page<ProviderEarning>> {
  const base =
    scope === 'own' ? '/api/provider/earnings' : '/api/provider/admin/earnings'
  const res = await api.get<ApiResponse<Page<ProviderEarning>>>(
    `${base}?p=${page}&page_size=${pageSize}`
  )
  return requireServerSuccess(res.data).data
}

export async function listProviderEarners(
  since: number,
  page: number,
  pageSize: number
): Promise<ProviderEarnersOverview> {
  const res = await api.get<ApiResponse<ProviderEarnersOverview>>(
    `/api/provider/admin/earners?since=${since}&p=${page}&page_size=${pageSize}`
  )
  return requireServerSuccess(res.data).data
}
