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
import { useQuery } from '@tanstack/react-query'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import {
  StaticDataTable,
  type StaticDataTableColumn,
} from '@/components/data-table'
import { EmptyState } from '@/components/empty-state'
import { StatusBadge } from '@/components/status-badge'
import { toIntlLocale } from '@/i18n/languages'
import { formatLogQuota, formatNumber, formatTimestamp } from '@/lib/format'

import { listProviderEarnings } from '../api'
import type { ProviderEarning, ProviderNodeScope } from '../types'
import { PageNav } from './page-nav'

const PAGE_SIZE = 20

// Ledger entries, newest first: one per settled request a node served. The
// request id matches the customer's usage log entry.
export function EarningTable(props: { scope: ProviderNodeScope }) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const [page, setPage] = useState(1)
  const { data, isLoading } = useQuery({
    queryKey: ['provider-earnings', props.scope, page],
    queryFn: () => listProviderEarnings(props.scope, page, PAGE_SIZE),
    refetchInterval: 30_000,
  })
  const entries = data?.items ?? []

  const columns: StaticDataTableColumn<ProviderEarning>[] = [
    {
      id: 'time',
      header: t('Time'),
      cell: (entry) => formatTimestamp(entry.created_at),
    },
    {
      id: 'node',
      header: t('Node'),
      cell: (entry) => (
        <div className='text-xs'>
          <div>#{entry.node_id}</div>
          {props.scope === 'admin' ? (
            <div className='text-muted-foreground'>
              {t('User')} {entry.user_id}
            </div>
          ) : null}
        </div>
      ),
    },
    { id: 'model', header: t('Model'), cell: (entry) => entry.model_name },
    {
      id: 'tokens',
      header: t('Tokens'),
      cell: (entry) => (
        <span className='text-xs'>
          {formatNumber(entry.prompt_tokens, locale)} /{' '}
          {formatNumber(entry.completion_tokens, locale)}
        </span>
      ),
    },
    {
      id: 'customer',
      header: t('Customer paid'),
      cell: (entry) => (
        <div className='space-y-1'>
          <div>{formatLogQuota(entry.customer_quota)}</div>
          {entry.estimated ? (
            <StatusBadge label={t('Estimated usage')} variant='warning' />
          ) : null}
        </div>
      ),
    },
    {
      id: 'earned',
      header: t('Earned'),
      cell: (entry) => (
        <span className='font-medium'>{formatLogQuota(entry.quota)}</span>
      ),
    },
    {
      id: 'request',
      header: t('Request ID'),
      cell: (entry) => (
        <span className='text-muted-foreground font-mono text-xs'>
          {entry.request_id}
        </span>
      ),
    },
  ]

  return (
    <div className='space-y-4'>
      <StaticDataTable
        columns={columns}
        data={entries}
        getRowKey={(entry) => entry.id}
        empty={!isLoading && entries.length === 0}
        emptyContent={
          <EmptyState
            title={t('No earnings yet')}
            description={t(
              'Earnings appear here as soon as your nodes serve paid requests.'
            )}
          />
        }
      />
      <PageNav
        page={page}
        total={data?.total ?? 0}
        pageSize={PAGE_SIZE}
        onPageChange={setPage}
      />
    </div>
  )
}
