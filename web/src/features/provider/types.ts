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
export const PROVIDER_NODE_STATUS = {
  PENDING: 1,
  ENROLLED: 2,
  REVIEW: 3,
  ACTIVE: 4,
  REVOKED: 5,
} as const

export interface ProviderNode {
  id: number
  user_id: number
  name: string
  status: number
  enroll_expires_at: number
  enrolled_at: number
  tailnet_ip: string
  channel_id: number
  // Comma-separated catalog models the gateway last found on the engine.
  models: string
  engine_port: number
  gpu: string
  agent_version: string
  online: boolean
  last_ok_at: number
  last_error: string
  created_at: number
}

export interface ProviderCatalogModel {
  name: string
  source: string
}

export interface ProviderOverview {
  enabled: boolean
  models: ProviderCatalogModel[]
  engine_port_min: number
  engine_port_max: number
  revenue_share: number
  page: number
  page_size: number
  total: number
  items: ProviderNode[]
}

export interface CreatedProviderNode {
  node: ProviderNode
  enroll_token: string
}

export type ProviderNodeScope = 'own' | 'admin'

// Quota amounts are in New API quota units; format with formatQuota.
export interface ProviderEarningTotals {
  quota: number
  customer_quota: number
  requests: number
  tokens: number
}

export interface ProviderEarningGroup extends ProviderEarningTotals {
  id: number
}

export interface ProviderEarningSummary {
  revenue_share: number
  total: ProviderEarningTotals
  since: ProviderEarningTotals
  nodes: ProviderEarningGroup[]
}

export interface ProviderEarning {
  id: number
  request_id: string
  user_id: number
  node_id: number
  channel_id: number
  model_name: string
  prompt_tokens: number
  completion_tokens: number
  customer_quota: number
  quota: number
  // The node returned no usage; the charge used the gateway's estimate.
  estimated: boolean
  created_at: number
}

export interface Page<T> {
  page: number
  page_size: number
  total: number
  items: T[]
}

export interface ProviderEarner extends ProviderEarningGroup {
  username: string
}

export interface ProviderEarnersOverview {
  revenue_share: number
  total: ProviderEarningTotals
  page: Page<ProviderEarner>
}
