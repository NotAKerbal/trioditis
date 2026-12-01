import { Button } from '@trioditis/ui/button'
import { ExternalLink } from 'lucide-react'
import type { ComponentProps } from 'react'
import { openOwnPage } from '~/lib/framed.ts'

/** Opens `path` on the app's own page, in a new tab, for what a frame can't do (lib/framed.ts). */
export function OwnPageButton({
  path,
  children = 'Continue on its own page',
  ...props
}: { path: string } & Omit<ComponentProps<typeof Button>, 'onClick'>) {
  return (
    <Button type="button" {...props} onClick={() => openOwnPage(path)}>
      <ExternalLink className="size-4" /> {children}
    </Button>
  )
}
