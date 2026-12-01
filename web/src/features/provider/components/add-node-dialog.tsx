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
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { CopyButton } from '@/components/copy-button'
import { Dialog } from '@/components/dialog'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { formatTimestamp } from '@/lib/format'

import { createProviderNode } from '../api'
import { buildJoinCommand } from '../lib'
import type { CreatedProviderNode, ProviderOverview } from '../types'

type AddNodeDialogProps = {
  open: boolean
  onOpenChange: (open: boolean) => void
  overview: ProviderOverview | null
}

// Creates a node and shows its enrollment token exactly once; the token is
// not stored by the server and cannot be shown again. The deployer on the
// GPU machine uses it to enroll the model it serves.
export function AddNodeDialog({
  open,
  onOpenChange,
  overview,
}: AddNodeDialogProps) {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const [name, setName] = useState('')
  const [created, setCreated] = useState<CreatedProviderNode | null>(null)

  const mutation = useMutation({
    mutationFn: () => createProviderNode(name.trim()),
    onSuccess: (data) => {
      setCreated(data)
      queryClient.invalidateQueries({ queryKey: ['provider-nodes'] })
    },
    onError: (error: Error) => toast.error(error.message),
  })

  const close = (next: boolean) => {
    if (!next) {
      setName('')
      setCreated(null)
      mutation.reset()
    }
    onOpenChange(next)
  }

  const models = overview?.models ?? []
  const portMin = overview?.engine_port_min ?? 0
  const portMax = overview?.engine_port_max ?? 0
  const command = created
    ? buildJoinCommand(
        window.location.origin,
        created.enroll_token,
        models[0]?.name ?? '<model>',
        portMin
      )
    : ''

  return (
    <Dialog
      open={open}
      onOpenChange={close}
      title={created ? t('Enrollment token') : t('Add a GPU node')}
      description={
        created
          ? t(
              'Give this token to the deployer on your GPU machine. It works once and is shown only now.'
            )
          : t('Give the machine a name you will recognize.')
      }
      contentClassName='sm:max-w-2xl'
      footer={
        created ? (
          <Button onClick={() => close(false)}>{t('Done')}</Button>
        ) : (
          <Button
            disabled={!name.trim() || mutation.isPending}
            onClick={() => mutation.mutate()}
          >
            {t('Create join command')}
          </Button>
        )
      }
    >
      {created ? (
        <div className='space-y-3'>
          <div className='space-y-1'>
            <Label>{t('Enrollment token')}</Label>
            <div className='relative'>
              <pre className='bg-muted overflow-x-auto rounded-md p-3 pe-12 font-mono text-xs'>
                {created.enroll_token}
              </pre>
              <CopyButton
                value={created.enroll_token}
                className='absolute end-2 top-1.5'
                aria-label={t('Copy enrollment token')}
              />
            </div>
          </div>
          <Alert>
            <AlertDescription className='space-y-1 text-sm'>
              <p>
                {t('Expires at {{time}}.', {
                  time: formatTimestamp(created.node.enroll_expires_at),
                })}
              </p>
              <p>
                {t(
                  'The deployer serves one of these models: {{models}}, on a port from {{min}} to {{max}}, then enrolls with this token. No root access or public IP is needed.',
                  {
                    models: models.map((m) => m.name).join(', '),
                    min: portMin,
                    max: portMax,
                  }
                )}
              </p>
            </AlertDescription>
          </Alert>
          <div className='space-y-1'>
            <Label>{t('Or connect with the reference connector')}</Label>
            <div className='relative'>
              <pre className='bg-muted overflow-x-auto rounded-md p-3 pe-12 text-xs leading-relaxed'>
                {command}
              </pre>
              <CopyButton
                value={command}
                className='absolute end-2 top-2'
                aria-label={t('Copy join command')}
              />
            </div>
          </div>
        </div>
      ) : (
        <div className='space-y-2'>
          <Label htmlFor='provider-node-name'>{t('Node name')}</Label>
          <Input
            id='provider-node-name'
            value={name}
            maxLength={32}
            autoFocus
            onChange={(e) => setName(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter' && name.trim() && !mutation.isPending) {
                mutation.mutate()
              }
            }}
          />
        </div>
      )}
    </Dialog>
  )
}
