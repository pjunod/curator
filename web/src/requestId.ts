// A fresh random id (UUID v4) for an idempotent request.
//
// crypto.randomUUID exists only in a secure context: HTTPS or localhost.
// Curator is normally opened over plain HTTP at a LAN address, where it is
// undefined. getRandomValues has no such limit, so ids are always built on it.
export function newRequestId(): string {
  const b = crypto.getRandomValues(new Uint8Array(16))
  b[6] = (b[6] & 0x0f) | 0x40
  b[8] = (b[8] & 0x3f) | 0x80
  const hex = Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('')
  return [hex.slice(0, 8), hex.slice(8, 12), hex.slice(12, 16), hex.slice(16, 20), hex.slice(20)].join('-')
}
