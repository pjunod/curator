import { useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ActionDialog, ActionNotice, focusActionTrigger } from './ActionDialog'
import { acceptCompletedStorageChange, previewCompletedStorageChange } from './api'
import { getStorageObservations, type StorageObservation } from './activityActions'

const changed = (root: StorageObservation) =>
  root.owner === 'Curator' && !!root.storageIdentity && !!root.observedStorageIdentity && root.storageIdentity !== root.observedStorageIdentity

// Lists Curator download folders whose drive identity no longer matches the
// recorded one, and lets an intentional drive replacement be reviewed and
// accepted. Returning the original drive recovers without any action here.
export function StorageChangeReview() {
  const qc = useQueryClient()
  const opener = useRef<HTMLElement | null>(null)
  const heading = useRef<HTMLHeadingElement | null>(null)
  const [review, setReview] = useState<StorageObservation | null>(null)
  const observations = useQuery({ queryKey: ['storage-observations'], queryFn: getStorageObservations, refetchInterval: 30_000 })
  const preview = useMutation({
    mutationFn: (root: StorageObservation) => previewCompletedStorageChange({
      root: root.path, expectedIdentity: root.storageIdentity!, observedIdentity: root.observedStorageIdentity!,
    }),
  })
  const accept = useMutation({
    mutationFn: acceptCompletedStorageChange,
    onSuccess: () => {
      opener.current = heading.current
      setReview(null)
      void qc.invalidateQueries({ queryKey: ['storage-observations'] })
      void qc.invalidateQueries({ queryKey: ['completed-inventory'] })
    },
  })
  const roots = observations.data?.roots.filter(changed) ?? []
  if (!roots.length && !accept.isSuccess && !review) return null

  return <section aria-labelledby="storage-change-title">
    <h4 id="storage-change-title" ref={heading} tabIndex={-1}>Changed download drives</h4>
    {roots.map(root => <div className="form-row" key={`${root.name ?? ''}/${root.role}/${root.path}`}>
      <span className="mono">{root.path}</span>
      {root.error && <span className="muted small">{root.error}</span>}
      <button disabled={observations.isError} onClick={event => {
        focusActionTrigger(event)
        opener.current = event.currentTarget
        accept.reset()
        preview.reset()
        setReview(root)
        preview.mutate(root)
      }}>Review replacement storage</button>
    </div>)}
    {accept.isSuccess && <ActionNotice>Replacement storage accepted for new requests.</ActionNotice>}
    {review && <ActionDialog title="Review replacement storage" returnFocus={opener} onClose={() => { if (!accept.isPending) setReview(null) }}>
      <p className="mono">{review.path}</p>
      <p>Reconnect the expected drive to recover automatically. Accept replacement storage when you intentionally changed drives.</p>
      {preview.isPending && <p role="status">Checking the current drive and affected requests…</p>}
      {preview.error && <p role="alert" className="error-text">{preview.error.message}</p>}
      {preview.data && <>
        <dl>
          <dt>Expected drive</dt><dd>{preview.data.expectedDescription}</dd>
          <dt>Observed drive</dt><dd>{preview.data.observedDescription}</dd>
        </dl>
        <p>This root has {preview.data.existingPayloads} previously recorded payloads and {preview.data.existingRequests} pre-change requests ({preview.data.inFlightRequests} still in flight).</p>
        <p>This allows new requests to use the replacement storage. Existing jobs keep their original storage requirements. It does not approve cleanup of existing payloads.</p>
        {!!preview.data.activeImports && <p role="status">Wait for {preview.data.activeImports} active imports to finish, then refresh this review.</p>}
      </>}
      {accept.error && <p role="alert" className="error-text">{accept.error.message}</p>}
      <div className="row-actions">
        <button disabled={preview.isPending || accept.isPending} onClick={() => preview.mutate(review)}>Refresh review</button>
        {preview.data && <button className="btn-accent" disabled={preview.isPending || accept.isPending || preview.data.activeImports > 0}
          onClick={() => { if (preview.data) accept.mutate(preview.data) }}>{accept.isPending ? 'Accepting…' : 'Accept replacement storage'}</button>}
      </div>
    </ActionDialog>}
  </section>
}
