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
import { describe, expect, test } from 'vitest'

import { buildJoinCommand, getProviderNodeState, startOfLocalDay } from '../lib'
import { PROVIDER_NODE_STATUS, type ProviderNode } from '../types'

const node: ProviderNode = {
  id: 1,
  user_id: 7,
  name: 'rig',
  status: PROVIDER_NODE_STATUS.PENDING,
  enroll_expires_at: 1000,
  enrolled_at: 0,
  tailnet_ip: '',
  channel_id: 0,
  model: '',
  engine_port: 0,
  gpu: '',
  agent_version: '',
  online: false,
  last_ok_at: 0,
  last_error: '',
  created_at: 0,
}

describe('getProviderNodeState', () => {
  test('pending node before its token expires waits for the machine', () => {
    expect(getProviderNodeState(node, 999).labelKey).toBe('Waiting for machine')
  })

  test('pending node at token expiry is shown as expired', () => {
    expect(getProviderNodeState(node, 1000).labelKey).toBe('Expired')
  })

  test('active node follows the gateway health result', () => {
    const active = { ...node, status: PROVIDER_NODE_STATUS.ACTIVE }
    expect(getProviderNodeState({ ...active, online: true }, 0).variant).toBe(
      'success'
    )
    expect(getProviderNodeState(active, 0).labelKey).toBe('Offline')
  })
})

describe('buildJoinCommand', () => {
  test('includes the server, token, model and port for the connector', () => {
    expect(buildJoinCommand('https://gw.example', 'dpe_x', 'qwen', 18080)).toBe(
      'dibu-provider join \\\n  --server https://gw.example \\\n  --token dpe_x \\\n  --model qwen \\\n  --port 18080'
    )
  })
})

describe('startOfLocalDay', () => {
  test('late evening maps to the same local midnight', () => {
    const evening = new Date(2026, 11, 1, 23, 59, 59)
    expect(startOfLocalDay(evening)).toBe(
      new Date(2026, 11, 1).getTime() / 1000
    )
  })
})
