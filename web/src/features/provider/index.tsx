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
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { SectionPageLayout } from '@/components/layout'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'

import { AddNodeDialog } from './components/add-node-dialog'
import { ProviderNodeTable } from './components/provider-node-table'
import type { ProviderOverview } from './types'

// The signed-in user's own GPU nodes.
export function ProviderNodes() {
  const { t } = useTranslation()
  const [adding, setAdding] = useState(false)
  const [overview, setOverview] = useState<ProviderOverview | null>(null)
  const enabled = overview?.enabled ?? false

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
          <div className='space-y-4'>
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
                  'Your machine runs {{model}} and connects to the gateway on its own; it needs no public IP. A node serves customers after an administrator approves it.',
                  { model: overview?.model }
                )}
              </p>
            ) : null}
            <ProviderNodeTable scope='own' onOverview={setOverview} />
          </div>
        </SectionPageLayout.Content>
      </SectionPageLayout>
      <AddNodeDialog
        open={adding}
        onOpenChange={setAdding}
        model={overview?.model ?? ''}
      />
    </>
  )
}

// Every provider node, for administrators.
export function ProviderReview() {
  const { t } = useTranslation()
  return (
    <SectionPageLayout>
      <SectionPageLayout.Title>{t('GPU Node Review')}</SectionPageLayout.Title>
      <SectionPageLayout.Content>
        <ProviderNodeTable scope='admin' />
      </SectionPageLayout.Content>
    </SectionPageLayout>
  )
}
