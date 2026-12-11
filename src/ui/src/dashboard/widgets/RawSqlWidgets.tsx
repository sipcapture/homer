import { lazy, Suspense, type ComponentType } from 'react'
import { ShieldAlert } from 'lucide-react'
import { useRawSqlAllowed } from '../../lib/rawSqlAccess'

/**
 * Widgets that work only by sending SQL to POST /query. For an account that
 * may not send SQL they show why they are empty instead of a refused request.
 */

const SmartInputPanel = lazy(() => import('./SmartInputPanel.jsx'))
const DataChartPanel = lazy(() => import('./DataChartPanel.jsx'))

export function RawSqlNotice() {
  return (
    <div
      role="note"
      data-testid="raw-sql-notice"
      className="flex h-full flex-col items-center justify-center gap-2 p-4 text-center text-xs text-muted-foreground"
    >
      <ShieldAlert className="size-5" aria-hidden="true" />
      <p className="font-medium text-foreground">This widget sends SQL</p>
      <p>Raw SQL is available to administrators only. Ask an administrator, or use the Search and Time Chart widgets.</p>
    </div>
  )
}

function gate(Panel: ComponentType<any>) {
  return function RawSqlGate(props: Record<string, unknown>) {
    const allowed = useRawSqlAllowed()
    if (!allowed) return <RawSqlNotice />
    return (
      <Suspense fallback={null}>
        <Panel {...props} />
      </Suspense>
    )
  }
}

export const SmartInputGated = gate(SmartInputPanel)
export const DataChartGated = gate(DataChartPanel)
