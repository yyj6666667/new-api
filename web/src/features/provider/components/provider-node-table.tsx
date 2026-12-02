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
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { ConfirmDialog } from '@/components/confirm-dialog'
import {
  StaticDataTable,
  type StaticDataTableColumn,
} from '@/components/data-table'
import { EmptyState } from '@/components/empty-state'
import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber, formatQuota, formatTimestamp } from '@/lib/format'

import {
  approveProviderNode,
  listProviderNodes,
  revokeProviderNode,
} from '../api'
import { getProviderNodeState } from '../lib'
import {
  PROVIDER_NODE_STATUS,
  type ProviderEarningGroup,
  type ProviderNode,
  type ProviderNodeScope,
  type ProviderOverview,
} from '../types'
import { PageNav } from './page-nav'

const PAGE_SIZE = 20

type PendingAction = { kind: 'approve' | 'revoke'; node: ProviderNode }

type ProviderNodeTableProps = {
  scope: ProviderNodeScope
  onOverview?: (overview: ProviderOverview) => void
  // Per-node earnings, shown to the owner.
  earnings?: ProviderEarningGroup[]
}

export function ProviderNodeTable({
  scope,
  onOverview,
  earnings,
}: ProviderNodeTableProps) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const queryClient = useQueryClient()
  const [page, setPage] = useState(1)
  const [action, setAction] = useState<PendingAction | null>(null)

  const { data, isLoading } = useQuery({
    queryKey: ['provider-nodes', scope, page],
    queryFn: async () => {
      const overview = await listProviderNodes(scope, page, PAGE_SIZE)
      onOverview?.(overview)
      return overview
    },
    // Node state changes on the server as machines join and probes run.
    refetchInterval: 10_000,
  })

  const mutation = useMutation({
    mutationFn: (pending: PendingAction) =>
      pending.kind === 'approve'
        ? approveProviderNode(pending.node.id)
        : revokeProviderNode(scope, pending.node.id),
    onSuccess: (_, pending) => {
      toast.success(
        t(pending.kind === 'approve' ? 'Node approved' : 'Node removed')
      )
      setAction(null)
      queryClient.invalidateQueries({ queryKey: ['provider-nodes'] })
    },
    onError: (error: Error) => toast.error(error.message),
  })

  const now = Math.floor(Date.now() / 1000)
  const nodes = data?.items ?? []
  const earningsByNode = new Map(earnings?.map((group) => [group.id, group]))

  const columns: StaticDataTableColumn<ProviderNode>[] = [
    {
      id: 'name',
      header: t('Node'),
      cell: (node) => (
        <div className='min-w-0'>
          <div className='font-medium'>{node.name}</div>
          <div className='text-muted-foreground text-xs'>
            #{node.id}
            {scope === 'admin' ? ` · ${t('User')} ${node.user_id}` : ''}
          </div>
        </div>
      ),
    },
    {
      id: 'status',
      header: t('Status'),
      cell: (node) => {
        const state = getProviderNodeState(node, now)
        return (
          <div className='max-w-xs space-y-1'>
            <StatusBadge label={t(state.labelKey)} variant={state.variant} />
            <p className='text-muted-foreground text-xs'>
              {t(state.descriptionKey)}
            </p>
          </div>
        )
      },
    },
    {
      id: 'machine',
      header: t('Machine'),
      cell: (node) => (
        <div className='text-xs'>
          <div className='font-medium'>
            {node.models ? node.models.split(',').join(', ') : '-'}
          </div>
          <div>{node.gpu || '-'}</div>
          {node.last_error && node.status !== PROVIDER_NODE_STATUS.REVOKED ? (
            <div
              className='text-muted-foreground max-w-xs truncate'
              title={node.last_error}
            >
              {node.last_error}
            </div>
          ) : null}
        </div>
      ),
    },
    ...(earnings
      ? [
          {
            id: 'earnings',
            header: t('Earned'),
            cell: (node: ProviderNode) => {
              const group = earningsByNode.get(node.id)
              return (
                <div className='text-xs'>
                  <div className='font-medium'>
                    {formatQuota(group?.quota ?? 0)}
                  </div>
                  <div className='text-muted-foreground'>
                    {t('Requests: {{value}}', {
                      value: formatNumber(group?.requests ?? 0, locale),
                    })}
                  </div>
                </div>
              )
            },
          },
        ]
      : []),
    {
      id: 'last_ok',
      header: t('Last healthy'),
      cell: (node) =>
        node.last_ok_at ? formatTimestamp(node.last_ok_at) : '-',
    },
    {
      id: 'actions',
      header: '',
      cell: (node) => (
        <div className='flex justify-end gap-2'>
          {scope === 'admin' && node.status === PROVIDER_NODE_STATUS.REVIEW ? (
            <Button
              size='sm'
              onClick={() => setAction({ kind: 'approve', node })}
            >
              {t('Approve')}
            </Button>
          ) : null}
          {node.status !== PROVIDER_NODE_STATUS.REVOKED ? (
            <Button
              size='sm'
              variant='outline'
              onClick={() => setAction({ kind: 'revoke', node })}
            >
              {t('Remove')}
            </Button>
          ) : null}
        </div>
      ),
    },
  ]

  return (
    <div className='space-y-4'>
      <StaticDataTable
        columns={columns}
        data={nodes}
        getRowKey={(node) => node.id}
        empty={!isLoading && nodes.length === 0}
        emptyContent={
          <EmptyState
            title={t('No GPU nodes yet')}
            description={
              scope === 'own'
                ? t('Add a node to start contributing compute.')
                : t('No provider has added a node.')
            }
          />
        }
      />
      <PageNav
        page={page}
        total={data?.total ?? 0}
        pageSize={PAGE_SIZE}
        onPageChange={setPage}
      />
      <ConfirmDialog
        open={action !== null}
        onOpenChange={(open) => !open && setAction(null)}
        title={
          action?.kind === 'approve'
            ? t('Approve this node?')
            : t('Remove this node?')
        }
        desc={
          action?.kind === 'approve'
            ? t(
                'The node starts serving customer requests whenever its health checks pass.'
              )
            : t(
                'The node stops serving requests and leaves the network. This cannot be undone.'
              )
        }
        destructive={action?.kind === 'revoke'}
        confirmText={action?.kind === 'approve' ? t('Approve') : t('Remove')}
        isLoading={mutation.isPending}
        handleConfirm={() => action && mutation.mutate(action)}
      />
    </div>
  )
}
