import { useEffect, useState } from 'react'
import { Modal } from './feedback'

// FailReasonModal shows the portal's 「查看失败原因」 text for a 验证失败
// account, fetched fresh each time it opens (no caching). target null = closed.
export default function FailReasonModal({
  target,
  load,
  onClose,
}: {
  target: { id: number; alias: string } | null
  load: (id: number) => Promise<{ found: boolean; content: string }>
  onClose: () => void
}) {
  const [loading, setLoading] = useState(false)
  const [content, setContent] = useState<string | null>(null)
  const [err, setErr] = useState<string | null>(null)

  useEffect(() => {
    if (!target) return
    let cancelled = false
    setLoading(true)
    setContent(null)
    setErr(null)
    load(target.id)
      .then(r => {
        if (!cancelled) setContent(r.found ? r.content : '')
      })
      .catch((e: any) => {
        if (!cancelled) setErr(e?.message || String(e))
      })
      .finally(() => {
        if (!cancelled) setLoading(false)
      })
    return () => {
      cancelled = true
    }
  }, [target, load])

  return (
    <Modal open={target != null} onClose={onClose} className="max-w-[720px]">
      <div className="bg-white border border-gray-200 rounded-lg p-5 shadow-lg">
        <h3 className="text-sm font-semibold mb-3 pr-8 break-all">验证失败原因 · {target?.alias}</h3>
        {loading ? (
          <div className="text-sm text-gray-500">加载中…</div>
        ) : err ? (
          <div className="bg-rose-50 border border-rose-200 text-rose-700 text-sm rounded-md px-3 py-2 break-words">{err}</div>
        ) : content ? (
          <pre className="max-h-[60vh] overflow-auto whitespace-pre-wrap break-words font-mono text-xs bg-gray-50 border border-gray-200 rounded-md p-3">
            {content}
          </pre>
        ) : (
          <div className="text-sm text-gray-500">暂无原因记录</div>
        )}
      </div>
    </Modal>
  )
}

// FailBadge is the red 验证失败 badge as a button that opens the reason.
export function FailBadge({ label, onClick }: { label: string; onClick: () => void }) {
  return (
    <button
      type="button"
      onClick={onClick}
      title="点击查看失败原因"
      className="inline-block px-2 py-0.5 rounded text-[11px] border bg-red-50 text-red-700 border-red-200 cursor-pointer hover:bg-red-100 hover:border-red-300 underline decoration-dotted underline-offset-2"
    >
      {label} ⓘ
    </button>
  )
}
