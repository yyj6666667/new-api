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
import type { StatusVariant } from '@/components/status-badge'

import { PROVIDER_NODE_STATUS, type ProviderNode } from './types'

type NodeState = {
  labelKey: string
  descriptionKey: string
  variant: StatusVariant
}

// What the owner sees for each lifecycle stage. Values are i18n keys.
export function getProviderNodeState(
  node: ProviderNode,
  nowSeconds: number
): NodeState {
  switch (node.status) {
    case PROVIDER_NODE_STATUS.PENDING:
      return node.enroll_expires_at <= nowSeconds
        ? {
            labelKey: 'Expired',
            descriptionKey:
              'The enrollment token expired before it was used. Remove this node and add a new one.',
            variant: 'neutral',
          }
        : {
            labelKey: 'Waiting for machine',
            descriptionKey:
              'Give the enrollment token to the deployer on your GPU machine.',
            variant: 'info',
          }
    case PROVIDER_NODE_STATUS.ENROLLED:
      return {
        labelKey: 'Connecting',
        descriptionKey:
          'The machine joined. Waiting for its engine to answer over the network.',
        variant: 'warning',
      }
    case PROVIDER_NODE_STATUS.REVIEW:
      return {
        labelKey: 'Awaiting review',
        descriptionKey:
          'The engine is reachable. An administrator will review the node before it serves requests.',
        variant: 'purple',
      }
    case PROVIDER_NODE_STATUS.ACTIVE:
      return node.online
        ? {
            labelKey: 'Online',
            descriptionKey: 'Serving requests.',
            variant: 'success',
          }
        : {
            labelKey: 'Offline',
            descriptionKey:
              'Health checks are failing, so no requests are sent. It resumes automatically when the engine is reachable again.',
            variant: 'danger',
          }
    default:
      return {
        labelKey: 'Removed',
        descriptionKey: 'This node no longer serves requests.',
        variant: 'neutral',
      }
  }
}

// The reference connector command; deployers may call the API directly. The
// gateway reads the served models from the engine, so none is declared.
export function buildJoinCommand(
  origin: string,
  token: string,
  port: number
): string {
  return [
    'dibu-provider join',
    `  --server ${origin}`,
    `  --token ${token}`,
    `  --port ${port}`,
  ].join(' \\\n')
}

// Start of the viewer's local day, in Unix seconds.
export function startOfLocalDay(now: Date): number {
  const start = new Date(now)
  start.setHours(0, 0, 0, 0)
  return Math.floor(start.getTime() / 1000)
}
