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

import { SectionPageLayout } from '@/components/layout'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { formatPercent } from '@/lib/format'

import { getProviderEarningSummary } from './api'
import { AddNodeDialog } from './components/add-node-dialog'
import { EarnerTable } from './components/earner-table'
import { EarningCards } from './components/earning-cards'
import { EarningTable } from './components/earning-table'
import { ProviderNodeTable } from './components/provider-node-table'
import { startOfLocalDay } from './lib'
import type { ProviderOverview } from './types'

// The signed-in user's own GPU nodes and what they earned.
export function ProviderNodes() {
  const { t } = useTranslation()
  const [adding, setAdding] = useState(false)
  const [overview, setOverview] = useState<ProviderOverview | null>(null)
  const enabled = overview?.enabled ?? false
  const summary = useQuery({
    queryKey: ['provider-earning-summary'],
    queryFn: () => getProviderEarningSummary(startOfLocalDay(new Date())),
    refetchInterval: 30_000,
  })

  // Dialogs sit outside SectionPageLayout: it renders only its slot children.
  return (
    <>
      <SectionPageLayout>
        <SectionPageLayout.Title>{t('My GPU Nodes')}</SectionPageLayout.Title>
        <SectionPageLayout.Actions>
          <Button disabled={!enabled} onClick={() => setAdding(true)}>
            {t('Add node')}
          </Button>
        </SectionPageLayout.Actions>
        <SectionPageLayout.Content>
          <div className='space-y-6'>
            {overview && !enabled ? (
              <Alert>
                <AlertDescription>
                  {t('Contributing compute is not open yet.')}
                </AlertDescription>
              </Alert>
            ) : null}
            {enabled ? (
              <p className='text-muted-foreground text-sm'>
                {t(
                  'Your machine serves a platform model and connects to the gateway on its own; it needs no public IP. A node serves customers after an administrator approves it, and you earn {{share}} of what customers pay for its requests.',
                  { share: formatPercent((overview?.revenue_share ?? 0) * 100) }
                )}
              </p>
            ) : null}
            <EarningCards
              summary={summary.data}
              loading={summary.isLoading}
              error={summary.isError}
            />
            <ProviderNodeTable
              scope='own'
              onOverview={setOverview}
              earnings={summary.data?.nodes ?? []}
            />
            <section className='space-y-3'>
              <h2 className='text-base font-semibold'>
                {t('Earnings details')}
              </h2>
              <EarningTable scope='own' />
            </section>
          </div>
        </SectionPageLayout.Content>
      </SectionPageLayout>
      <AddNodeDialog
        open={adding}
        onOpenChange={setAdding}
        overview={overview}
      />
    </>
  )
}

// Every provider node and provider earnings, for administrators.
export function ProviderReview() {
  const { t } = useTranslation()
  return (
    <SectionPageLayout>
      <SectionPageLayout.Title>{t('GPU Node Review')}</SectionPageLayout.Title>
      <SectionPageLayout.Content>
        <Tabs defaultValue='nodes' className='space-y-4'>
          <TabsList>
            <TabsTrigger value='nodes'>{t('Nodes')}</TabsTrigger>
            <TabsTrigger value='earners'>
              {t('Earnings by provider')}
            </TabsTrigger>
            <TabsTrigger value='entries'>{t('Earnings details')}</TabsTrigger>
          </TabsList>
          <TabsContent value='nodes'>
            <ProviderNodeTable scope='admin' />
          </TabsContent>
          <TabsContent value='earners'>
            <EarnerTable />
          </TabsContent>
          <TabsContent value='entries'>
            <EarningTable scope='admin' />
          </TabsContent>
        </Tabs>
      </SectionPageLayout.Content>
    </SectionPageLayout>
  )
}
