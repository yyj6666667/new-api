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
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber, formatQuota } from '@/lib/format'

import { listProviderEarners } from '../api'
import type { ProviderEarner } from '../types'
import { PageNav } from './page-nav'

const PAGE_SIZE = 20

// Every provider's all-time totals, largest earner first, for administrators
// settling with providers outside the gateway.
export function EarnerTable() {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const [page, setPage] = useState(1)
  const { data, isLoading } = useQuery({
    queryKey: ['provider-earners', page],
    queryFn: () => listProviderEarners(0, page, PAGE_SIZE),
    refetchInterval: 30_000,
  })
  const earners = data?.page.items ?? []

  const columns: StaticDataTableColumn<ProviderEarner>[] = [
    {
      id: 'provider',
      header: t('Provider'),
      cell: (earner) => (
        <div>
          <div className='font-medium'>{earner.username || '-'}</div>
          <div className='text-muted-foreground text-xs'>
            {t('User')} {earner.id}
          </div>
        </div>
      ),
    },
    {
      id: 'requests',
      header: t('Requests'),
      cell: (earner) => formatNumber(earner.requests, locale),
    },
    {
      id: 'tokens',
      header: t('Tokens'),
      cell: (earner) => formatNumber(earner.tokens, locale),
    },
    {
      id: 'customer',
      header: t('Customers paid'),
      cell: (earner) => formatQuota(earner.customer_quota),
    },
    {
      id: 'earned',
      header: t('Earned'),
      cell: (earner) => (
        <span className='font-medium'>{formatQuota(earner.quota)}</span>
      ),
    },
  ]

  return (
    <div className='space-y-4'>
      {data ? (
        <p className='text-muted-foreground text-sm'>
          {t(
            'All providers: {{earned}} earned from {{paid}} paid by customers over {{requests}} requests.',
            {
              earned: formatQuota(data.total.quota),
              paid: formatQuota(data.total.customer_quota),
              requests: formatNumber(data.total.requests, locale),
            }
          )}
        </p>
      ) : null}
      <StaticDataTable
        columns={columns}
        data={earners}
        getRowKey={(earner) => earner.id}
        empty={!isLoading && earners.length === 0}
        emptyContent={
          <EmptyState
            title={t('No earnings yet')}
            description={t('No provider node has served a paid request.')}
          />
        }
      />
      <PageNav
        page={page}
        total={data?.page.total ?? 0}
        pageSize={PAGE_SIZE}
        onPageChange={setPage}
      />
    </div>
  )
}
