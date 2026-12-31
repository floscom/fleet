# Fleet wire protocol v1: guide for native clients

This is the complete guide for writing a fleet client: the macOS app first,
later iOS, Android, Windows or anything else. It covers everything that is
not obvious from the message definitions in
[`proto/fleet/v1/fleet.proto`](../proto/fleet/v1/fleet.proto): discovery,
transport, TLS pinning, framing, pairing, authentication, the semantics and
error codes of every request, events, terminal streaming and the agent
state machine.

The Go client in `internal/client` is the reference implementation. All
statements here were checked against the daemon code in `internal/daemon`,
`internal/identity`, `internal/wire` and `internal/discovery`. The test
vectors at the end are asserted by `internal/identity/vectors_test.go` and
`internal/wire/vectors_test.go`, so the document and the code cannot drift
apart silently.

Contents:

1. [Overview](#1-overview)
2. [Discovery (mDNS / DNS-SD)](#2-discovery-mdns--dns-sd)
3. [Transport and TLS pinning](#3-transport-and-tls-pinning)
4. [Framing](#4-framing)
5. [Code generation](#5-code-generation)
6. [Handshake](#6-handshake)
7. [Pairing](#7-pairing)
8. [Authentication](#8-authentication)
9. [Storing the device key and paired servers](#9-storing-the-device-key-and-paired-servers)
10. [Requests, responses and pushed messages](#10-requests-responses-and-pushed-messages)
11. [RPC reference](#11-rpc-reference)
12. [Events (Subscribe)](#12-events-subscribe)
13. [Terminal streaming](#13-terminal-streaming)
14. [Agent state machine](#14-agent-state-machine)
15. [Connection rules and limits](#15-connection-rules-and-limits)
16. [Worked examples](#16-worked-examples)
17. [Test vectors](#17-test-vectors)
18. [Client checklist](#18-client-checklist)

---

## 1. Overview

```
 macOS app                                   server (daemon host)
 ─────────                                   ─────────────────────
 NWBrowser  ── mDNS _fleet._tcp ──────────▶  fleet daemon (advertises)
 NWConnection ─ TCP :7420 + TLS 1.3 ──────▶  self-signed cert, pinned by SHA-256
      │   4-byte length + protobuf frames
      │   ServerHello ◀──
      │   PairRequest / AuthRequest ──▶
      │   requests ──▶ ◀── responses, events, terminal output
      ▼
 SwiftTerm  ◀── raw VT bytes ── tmux client in a PTY ── tmux session "fleet-<id>"
```

- One daemon per server. It runs agent CLIs (Claude Code, Codex, a shell)
  inside tmux sessions and keeps them running across daemon restarts.
- Clients pair once with a short code, then authenticate with an Ed25519
  device key on every connection. There are no accounts and no cloud relay.
- Every paired device has full access in v1: it can do everything the
  local CLI can do, including pairing and revoking other devices.

## 2. Discovery (mDNS / DNS-SD)

The daemon advertises itself when its TCP listener is on and mDNS is enabled
(`mdns = true`, the default, and no `--no-mdns` flag).

| Item          | Value |
|---------------|-------|
| Service type  | `_fleet._tcp` |
| Domain        | `local.` |
| Instance name | the server name (`name` in `config.toml`, default the hostname), cut to 63 bytes |
| SRV port      | the TLS port (default 7420) |
| TXT `v`       | `1`, the protocol version. Ignore services with any other value. |
| TXT `id`      | the server id: full lowercase hex SHA-256 of the daemon's certificate (64 hex digits) |
| TXT `name`    | the server name (at most 200 bytes) |
| TXT `web`     | optional: the port of the daemon's web dashboard (plain HTTP, same host), present when it is reachable from the LAN. Apps may offer to open `http://<address>:<web>/`. |

How to use it:

- Show discovered daemons by `name`. Use `id` to recognise a daemon you have
  already paired with, even if its IP address changed.
- mDNS is not authenticated. Anyone on the LAN can advertise any `id`. The
  TLS pin (section 3) is what actually identifies a daemon; the TXT `id` is
  only a hint for finding it.
- The default listener is IPv4 only (`0.0.0.0:7420`). Prefer the IPv4
  addresses of a resolved service. The Go client drops IPv6 link-local
  addresses because mDNS answers carry no zone.
- For a paired server, first try the addresses it named the last time
  (`AuthResponse.addrs`) that are on a network this device is on, then the
  last address that worked, then the Tailscale ones it named (100.64.0.0/10,
  fd7a:115c:a1e0::/48). Start each about 300 ms after the one before and
  keep the first that connects: the pin makes a wrong machine harmless. If
  all fail, browse for a service whose TXT `id` equals the stored server id
  and try its addresses. Update the stored address when one works. This is
  what `client.Connect` does.

On Apple platforms:

```swift
import Network

let browser = NWBrowser(for: .bonjourWithTXTRecord(type: "_fleet._tcp", domain: nil),
                        using: .tcp)
browser.browseResultsChangedHandler = { results, _ in
    for r in results {
        guard case let .service(name, _, _, _) = r.endpoint,
              case let .bonjour(txt) = r.metadata,
              txt["v"] == "1", let id = txt["id"] else { continue }
        let display = txt["name"] ?? name
        // r.endpoint can be passed straight to NWConnection (section 3).
        print(display, id)
    }
}
browser.start(queue: .main)
```

The app needs `NSLocalNetworkUsageDescription` and `NSBonjourServices =
["_fleet._tcp"]` in its Info.plist. A sandboxed macOS app also needs the
`com.apple.security.network.client` entitlement.

## 3. Transport and TLS pinning

| Transport | Address | Authentication |
|-----------|---------|----------------|
| Remote    | TCP, default `0.0.0.0:7420` (`listen` in `config.toml`; `"off"` disables it) | TLS 1.3, then pairing or device auth |
| Local     | Unix socket `$FLEET_HOME/fleet.sock` (mode 0600; `FLEET_HOME` defaults to `~/.fleet`) | none: `ServerHello.auth_required = false` |

Native apps use the remote transport. The local socket is for the CLI and
for `fleet hook` on the daemon host.

TLS rules:

- TLS 1.3 only. The daemon has one long-lived self-signed ECDSA P-256
  certificate (valid 10 years). It never asks for a client certificate;
  devices authenticate inside the protocol instead.
- Do **not** validate the chain or the hostname. Instead compute
  `fp = SHA-256(DER of the leaf certificate)`, 32 bytes. `hex(fp)` in lower
  case is the **server id**.
- Paired server: refuse the TLS handshake unless `hex(fp)` equals the stored
  server id.
- Pairing (no server id yet): accept any certificate, but remember `fp`.
  The user must confirm it before the pairing proof is sent (section 7).
- Always keep the `fp` observed on *this* connection. The pairing proof and
  the auth signature are bound to it, so a man in the middle who presents
  another certificate cannot reuse them.
- After `ServerHello` arrives, check that `hello.server_id == hex(fp)` and
  close the connection if it does not.
- The daemon closes a connection whose TLS handshake takes longer than 15 s.

Network.framework sketch (macOS 12+ / iOS 15+):

```swift
import Network
import CryptoKit
import Security

extension Data {
    var hex: String { map { String(format: "%02x", $0) }.joined() }
}

/// Holds the certificate fingerprint observed during the TLS handshake.
final class ObservedFingerprint: @unchecked Sendable {
    private let lock = NSLock()
    private var _value: Data?
    var value: Data? { lock.withLock { _value } }
    func set(_ v: Data) { lock.withLock { _value = v } }
}

/// pin: the stored server id (64 lowercase hex digits), or nil while pairing.
func fleetParameters(pin: String?, observed: ObservedFingerprint) -> NWParameters {
    let tls = NWProtocolTLS.Options()
    let sec = tls.securityProtocolOptions
    sec_protocol_options_set_min_tls_protocol_version(sec, .TLSv13)
    sec_protocol_options_set_verify_block(sec, { _, secTrust, complete in
        let trust = sec_trust_copy_ref(secTrust).takeRetainedValue()
        guard let chain = SecTrustCopyCertificateChain(trust) as? [SecCertificate],
              let leaf = chain.first else { complete(false); return }
        let der = SecCertificateCopyData(leaf) as Data
        let fp = Data(SHA256.hash(data: der))
        observed.set(fp)
        if let pin {
            complete(fp.hex == pin)   // paired: only the pinned certificate
        } else {
            complete(true)            // pairing: user confirms fp.hex before the proof is sent
        }
    }, DispatchQueue(label: "fleet.tls.verify"))

    let tcp = NWProtocolTCP.Options()
    tcp.enableKeepalive = true
    tcp.keepaliveIdle = 30
    return NWParameters(tls: tls, tcp: tcp)
}

// Connect to a stored address or straight to a Bonjour result:
// let conn = NWConnection(host: "192.168.1.20", port: 7420, using: fleetParameters(pin: id, observed: fp))
// let conn = NWConnection(to: browseResult.endpoint, using: fleetParameters(pin: nil, observed: fp))
```

## 4. Framing

Each message on the stream is one frame:

```
+--------------------------+-------------------------------+
| length: uint32 big-endian | protobuf bytes (length bytes) |
+--------------------------+-------------------------------+
```

- Client to daemon: `fleet.v1.ClientMessage`. Daemon to client:
  `fleet.v1.ServerMessage`. There are no other message types on the wire.
- The maximum frame is 4 MiB (4194304 bytes) in both directions.
- Until a TLS connection has paired or authenticated, the daemon accepts at
  most 64 KiB per frame. A larger length prefix closes the connection.
- A frame that is not valid protobuf closes the connection.
- A length of 0 is a valid, empty message.
- Frames are never interleaved: every write is one whole frame. Serialize
  your writes (for example with an actor or a serial queue).

Swift sketch:

```swift
func sendFrame(_ conn: NWConnection, _ msg: Fleet_V1_ClientMessage) throws {
    let body: Data = try msg.serializedBytes()   // serializedData() on older SwiftProtobuf
    var len = UInt32(body.count).bigEndian
    var frame = Data(bytes: &len, count: 4)
    frame.append(body)
    conn.send(content: frame, completion: .contentProcessed { _ in })
}

func receiveFrame(_ conn: NWConnection,
                  _ done: @escaping (Result<Fleet_V1_ServerMessage, Error>) -> Void) {
    conn.receive(minimumIncompleteLength: 4, maximumLength: 4) { hdr, _, _, err in
        if let err { return done(.failure(err)) }
        guard let hdr, hdr.count == 4 else { return done(.failure(FleetError.closed)) }
        let n = hdr.reduce(0) { $0 << 8 | Int($1) }
        guard n <= 4 << 20 else { return done(.failure(FleetError.frameTooLarge)) }
        if n == 0 { return done(Result { try Fleet_V1_ServerMessage(serializedBytes: Data()) }) }
        conn.receive(minimumIncompleteLength: n, maximumLength: n) { body, _, _, err in
            if let err { return done(.failure(err)) }
            guard let body, body.count == n else { return done(.failure(FleetError.closed)) }
            done(Result { try Fleet_V1_ServerMessage(serializedBytes: body) })
        }
    }
}
```

## 5. Code generation

Generate message types from `proto/fleet/v1/fleet.proto` with
[buf](https://buf.build). The Go code in `gen/fleetv1` comes from
`buf.gen.yaml` (`make proto`). For Swift, save this as
`buf.gen.swift.yaml` next to `buf.yaml` in the fleet repository:

```yaml
# buf.gen.swift.yaml: Swift types for the fleet protocol.
# Run from the fleet repository root:
#   buf generate --template buf.gen.swift.yaml
version: v2
plugins:
  # Remote plugin, runs on the Buf Schema Registry (no local install needed).
  # Pin a version to keep builds reproducible.
  - remote: buf.build/apple/swift
    out: ../fleet-macos/Sources/FleetProto
    opt:
      - Visibility=Public
      - FileNaming=DropPath
  # Or with a locally installed protoc-gen-swift (brew install swift-protobuf):
  # - local: protoc-gen-swift
  #   out: ../fleet-macos/Sources/FleetProto
  #   opt: [Visibility=Public, FileNaming=DropPath]
inputs:
  - directory: proto
```

Adjust `out` to your app project. The output is one file, `fleet.pb.swift`.
Add the [swift-protobuf](https://github.com/apple/swift-protobuf) runtime
package to the app, same major version as the generator. The generated
types are prefixed with the proto package: `Fleet_V1_ClientMessage`,
`Fleet_V1_ServerMessage`, `Fleet_V1_Agent`, and so on. A `oneof` becomes an
optional enum (`msg: Fleet_V1_ClientMessage.OneOf_Msg?`) with one accessor
per case (`m.ping = Fleet_V1_Ping()` selects that case).

No RPC stubs are needed or wanted: the protocol is not gRPC. You only need
the message types.

Other platforms, same `inputs` block:

| Platform | Plugin(s) | Notes |
|----------|-----------|-------|
| Kotlin / Android | `remote: buf.build/protocolbuffers/java` plus `remote: buf.build/protocolbuffers/kotlin` (both with `opt: lite` for Android) | Kotlin DSL builders on top of the Java classes; runtime `com.google.protobuf:protobuf-kotlin-lite` |
| C# / .NET | `remote: buf.build/protocolbuffers/csharp` | runtime NuGet `Google.Protobuf` |
| TypeScript | `remote: buf.build/bufbuild/es` | runtime `@bufbuild/protobuf` |

Unknown fields and unknown enum values must be tolerated: newer daemons may
add fields within protocol version 1.

## 6. Handshake

The daemon speaks first. On every connection, local or remote:

1. The daemon sends `ServerMessage{id: 0, hello: ServerHello}` without being
   asked:
   - `protocol_version`: `PROTOCOL_VERSION_1` (1). Refuse any other value.
   - `server_id`: hex SHA-256 of the certificate. Must equal `hex(fp)`.
   - `server_name`, `daemon_version`.
   - `nonce`: 32 random bytes, new for every connection. Sign it in
     `AuthRequest`.
   - `auth_required`: `true` on TLS, `false` on the local Unix socket.
2. If `auth_required` is true, the only requests accepted before pairing or
   authenticating are `PairRequest`, `AuthRequest` and `Ping`. Anything else
   gets `Error{ERROR_CODE_UNAUTHENTICATED, "authenticate or pair first"}`.
3. The client sends `PairRequest` (first time) or `AuthRequest` (already
   paired). On success the connection is authenticated for its lifetime.

A client never has to send a version. The daemon checks nothing about the
client except the pairing proof or signature.

## 7. Pairing

Pairing registers a new device's Ed25519 public key with the daemon, using
a short one-time code shown on the server.

### 7.1 What the user sees

On the server (or on any already paired device), `fleet pair` prints:

```
Pairing code for studio (single use, expires 14:05:09, in 5m):

        A B C D - E F G H

Server fingerprint: 3b44 05b1 be5c 9a1f 7d20 c4e6 a8b1 f03e 5d7c 9b2a 4e6f 8a0c 1d3e 5f7a 9b0c 2d4e
(the new device must confirm this fingerprint before it sends the code)

On the other machine run:

    fleet connect studio --code ABCD-EFGH --fingerprint 3b4405b1be5c9a1f
```

With Tailscale running on the server, the command names the server's
Tailscale address instead of its host name.

A paired app can issue a code itself with `CreatePairingCodeRequest` and
show the code plus `server_id` the same way.

### 7.2 The code

- 8 characters of Crockford base32, alphabet
  `0123456789ABCDEFGHJKMNPQRSTVWXYZ`, so 40 bits. Displayed as `ABCD-EFGH`.
- Single use. It expires after its TTL: 300 s by default, and the daemon
  never allows more than 300 s.
- Issuing a new code invalidates the previous one. At most one code is live.
- Each failed `PairRequest` counts against the live code; after 5 failures
  the code is gone and the user must create a new one.

**Normalization.** Both sides compute the proof from the normalized code:

1. Convert to upper case.
2. Remove `-`, space and tab.
3. Map `O` to `0`, and `I` and `L` to `1`.
4. The result must be exactly 8 characters, all from the alphabet above.

If the user's input does not normalize, reject it locally and do not send
anything: every failed attempt uses up one of the code's 5 tries.

### 7.3 Sequence

```
Client                                                   Daemon
  |                                                        |
  |---- TCP connect, TLS 1.3 handshake -------------------->|
  |     (no pin; record fp = SHA-256(leaf cert DER))       |
  |<--- ServerMessage{id:0, hello}  -----------------------|
  |     check protocol_version == 1                        |
  |     check hello.server_id == hex(fp)                   |
  |                                                        |
  |  ** show hex(fp) to the user; they confirm it matches  |
  |  ** the fingerprint `fleet pair` printed (at least the |
  |  ** first 16 hex digits). Abort if not.                |
  |                                                        |
  |---- ClientMessage{id:1, pair: PairRequest{            |
  |        device_name, device_public_key (32 B),         |
  |        proof, device_platform}} ---------------------->|
  |                                   redeem code: HMAC   |
  |                                   check, store device |
  |<--- ServerMessage{id:1, pair: PairResponse{           |
  |        device_id, server_proof, server_id,            |
  |        server_name}} ----------------------------------|
  |     verify server_proof (constant time)                |
  |     store {server_id = hex(fp), device_id, name, addr} |
  |                                                        |
  |     connection is authenticated; send requests         |
```

On failure the daemon replies `Error{ERROR_CODE_PAIRING_FAILED}` (wrong,
expired or used-up code) or `Error{ERROR_CODE_INVALID_ARGUMENT}` (public key
not 32 bytes). See section 15 for when it also closes the connection.

### 7.4 Byte constructions

All `||` are plain byte concatenation, no length prefixes or separators.

```
key          = UTF-8(normalized code)                        # 8 bytes, e.g. "ABCDEFGH"
fp           = SHA-256(server certificate DER)               # 32 bytes, observed on this connection
pub          = device Ed25519 public key                     # 32 bytes

proof        = HMAC-SHA256(key, "fleet-pair-v1"        || fp || pub)   # 32 bytes, sent in PairRequest.proof
server_proof = HMAC-SHA256(key, "fleet-pair-server-v1" || fp || pub)   # 32 bytes, received in PairResponse
device_id    = lowercase hex of the first 16 bytes of SHA-256(pub)     # 32 hex digits
```

The labels are ASCII without a terminating NUL: `fleet-pair-v1` is 13
bytes, `fleet-pair-server-v1` is 20 bytes.

Field rules:

- `device_name`: shown in `fleet devices`. The daemon trims it, removes
  control characters and cuts it to 64 bytes. Empty becomes `"device"`.
- `device_platform`: free-form, for example `"macOS 26.0"`. Same cleaning.
- Pairing the same public key again replaces the stored device (same
  `device_id`).

### 7.5 Why confirming the fingerprint is required

The proof is an HMAC keyed with a 40-bit code. Anyone who receives a proof
can try all 2^40 codes offline in minutes. An active man in the middle on
the LAN could present its own certificate, collect the proof, crack the
code, and pair with the real daemon while the code is still valid. The
check that stops this is the user comparing the fingerprint the app observed
with the one `fleet pair` printed, **before** the proof is sent. The server
proof then protects the client against a daemon that does not know the code.

A fingerprint is accepted when the observed server id starts with what the
user confirmed; require at least 16 hex digits (64 bits). Show it in groups
of 4 digits. A good UI shows the first 16 digits prominently and asks the
user to compare them with the server's screen, or lets them type or scan
them.

Swift sketch of the crypto:

```swift
import CryptoKit

func normalizeCode(_ s: String) -> String? {
    let alphabet = Set("0123456789ABCDEFGHJKMNPQRSTVWXYZ")
    var out = ""
    for var c in s.uppercased() {
        if c == "-" || c == " " || c == "\t" { continue }
        if c == "O" { c = "0" }
        if c == "I" || c == "L" { c = "1" }
        guard alphabet.contains(c) else { return nil }
        out.append(c)
    }
    return out.count == 8 ? out : nil
}

func pairMAC(_ label: String, code: String, fp: Data, pub: Data) -> Data {
    let key = SymmetricKey(data: Data(code.utf8))           // normalized code
    var msg = Data(label.utf8); msg.append(fp); msg.append(pub)
    return Data(HMAC<SHA256>.authenticationCode(for: msg, using: key))
}

let pub = deviceKey.publicKey.rawRepresentation             // 32 bytes
let proof = pairMAC("fleet-pair-v1", code: normalized, fp: fp, pub: pub)
// ... send PairRequest, receive PairResponse, then:
var serverMsg = Data("fleet-pair-server-v1".utf8)
serverMsg.append(fp); serverMsg.append(pub)
guard HMAC<SHA256>.isValidAuthenticationCode(response.serverProof,     // constant time
                                             authenticating: serverMsg,
                                             using: SymmetricKey(data: Data(normalized.utf8)))
else { throw FleetError.serverProof }  // do not store the pin
```

## 8. Authentication

Every later connection authenticates with the device key.

```
Client                                                   Daemon
  |---- TCP connect, TLS 1.3 (pinned: hex(fp) == server id) ->|
  |<--- ServerMessage{id:0, hello{nonce, ...}} --------------|
  |     check protocol_version == 1, hello.server_id == hex(fp)
  |---- ClientMessage{id:1, auth: AuthRequest{               |
  |        device_id, signature}} -------------------------->|
  |                              look up device, verify sig |
  |<--- ServerMessage{id:1, auth: AuthResponse{device_name,   |
  |        addrs}} ------------------------------------------|
```

```
auth_message = "fleet-auth-v1" || hello.nonce || fp        # 13 + 32 + 32 = 77 bytes
signature    = Ed25519-Sign(device private key, auth_message)   # 64 bytes
```

- `device_id` is the one from `PairResponse` (it always equals the value
  derived from the public key, section 7.4).
- `fp` is the fingerprint observed on this connection, not the stored one.
  They are equal because of the pin, but binding to the observed value keeps
  the signature useless on any other TLS session.
- CryptoKit's `Curve25519.Signing` is Ed25519:
  `try key.signature(for: authMessage)`. Apple's implementation may produce
  randomized signatures; the daemon accepts them (verification is standard
  Ed25519).
- Errors: an unknown or revoked `device_id` gets
  `Error{ERROR_CODE_UNAUTHENTICATED, "unknown or revoked device"}` and the
  connection is closed at once. Treat this as "unpaired": drop the stored
  server and ask the user to pair again. A bad signature gets
  `ERROR_CODE_UNAUTHENTICATED, "authentication failed"`.

```swift
var msg = Data("fleet-auth-v1".utf8)
msg.append(hello.nonce)
msg.append(fp)
var req = Fleet_V1_ClientMessage()
req.id = nextID()
req.auth = .with {
    $0.deviceID = stored.deviceID
    $0.signature = try deviceKey.signature(for: msg)
}
```

## 9. Storing the device key and paired servers

- **Device key.** Create one `Curve25519.Signing.PrivateKey()` per
  installation and keep it in the Keychain: store
  `privateKey.rawRepresentation` (the 32-byte seed) as a
  `kSecClassGenericPassword` item with
  `kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly`, so it never syncs or
  leaves the device. The Secure Enclave does not support Ed25519, so the key
  cannot live there. Reuse the same key for every server; the daemon only
  learns the public key.
- **Paired servers.** For each server store: server id (64 hex digits, the
  pin), device id, server name, last working address (`host:port`), and when
  it was paired. None of it is secret, but the server id is a security
  anchor: keep it where other apps cannot change it (the Keychain or the
  app's own container). The Go CLI stores the same fields in
  `~/.fleet/servers.json`.
- **Forgetting a server** only deletes local data. To remove the device on
  the server side, revoke it there (`RevokeDeviceRequest`, or
  `fleet devices revoke`).
- If the daemon's certificate changes (its `identity/` folder was deleted),
  the pin no longer matches and the device must pair again. Never replace a
  stored pin silently; show an explicit "the server's identity changed"
  error.

## 10. Requests, responses and pushed messages

- Every request carries a non-zero `id` chosen by the client. Use a
  per-connection counter starting at 1. The response, or an `Error`, carries
  the same `id`.
- Any request can fail with `ServerMessage{id, error: Error{code, message}}`
  instead of its normal response. `message` is for humans and may change;
  branch on `code`.
- The daemon handles one connection's requests **strictly one at a time, in
  order**, and its responses come back in request order. A slow request
  therefore delays everything sent after it on the same connection:
  `RunAgentRequest` can take seconds (git worktree creation, up to a 60 s
  limit; a `clone_url` clone, up to 10 minutes), `ListAdaptersRequest` runs each CLI's `--version` the first time
  (up to 3 s each), and `DetachRequest` waits up to 5 s. Use separate
  connections for independent work (section 13).
- Pushed messages have `id` 0 and can arrive at any time between responses:
  `Event` (after `SubscribeRequest`), `TerminalOutput` and `TerminalClosed`
  (while attached).
- `TerminalInput` and `TerminalResize` are fire-and-forget: send them with
  `id` 0. They never get a reply, not even an `Error`; failures (unknown
  attachment, read-only terminal, zero size) are only logged by the daemon.
  Do not send them with a non-zero id: success still sends nothing, so the
  request would never complete.
- A `ClientMessage` with no `msg` set, or with a message type this daemon
  does not know (for example from a newer client), gets
  `ERROR_CODE_INVALID_ARGUMENT`.
- The daemon never sends requests to the client and never pings. To detect
  a dead link, send `Ping` (for example every 30 s while in the foreground)
  and enable TCP keepalive. An authenticated connection has no idle timeout.

A small correlation table is enough:

```swift
actor FleetConnection {
    private var nextID: UInt64 = 1
    private var pending: [UInt64: CheckedContinuation<Fleet_V1_ServerMessage, Error>] = [:]

    func call(_ build: (inout Fleet_V1_ClientMessage) -> Void) async throws -> Fleet_V1_ServerMessage {
        var m = Fleet_V1_ClientMessage()
        build(&m)
        m.id = nextID; nextID += 1
        let id = m.id
        return try await withCheckedThrowingContinuation { cont in
            pending[id] = cont
            do { try send(m) } catch { pending.removeValue(forKey: id)?.resume(throwing: error) }
        }
    }

    /// Called by the read loop for every frame.
    func dispatch(_ m: Fleet_V1_ServerMessage) {
        if m.id != 0, let cont = pending.removeValue(forKey: m.id) {
            if case let .error(e)? = m.msg { cont.resume(throwing: FleetError.server(e.code, e.message)) }
            else { cont.resume(returning: m) }
            return
        }
        switch m.msg {
        case .event(let ev)?:           handleEvent(ev)
        case .terminalOutput(let o)?:   handleOutput(o)
        case .terminalClosed(let c)?:   handleClosed(c)
        default: break                  // hello is handled before the loop starts
        }
    }
}
```

When the connection drops, fail every pending continuation.

## 11. RPC reference

Every request below needs an authenticated connection (on TLS) and gets
`ERROR_CODE_UNAUTHENTICATED` otherwise. A connection whose device was
revoked is closed on its next request (the request gets
`UNAUTHENTICATED, "device revoked"` first if its id is non-zero).

Errors marked *(any)* can come from almost every request:
`ERROR_CODE_INTERNAL` for unexpected failures (I/O, tmux or git errors).

### Error codes

| Code | Meaning in this daemon |
|------|------------------------|
| `INTERNAL` (1) | unexpected failure; the message has details |
| `INVALID_ARGUMENT` (2) | malformed request, or an operation that does not fit the current state (agent not running, agent busy, not a directory, duplicate root) |
| `NOT_FOUND` (3) | unknown agent, root, adapter or device, not attached, or a missing directory |
| `ALREADY_EXISTS` (4) | agent name taken by a live agent; already attached to that agent on this connection |
| `UNAUTHENTICATED` (5) | not authenticated, unknown or revoked device, bad signature, or a message not allowed on this transport |
| `PERMISSION_DENIED` (6) | adapter not allowed in that root; input to a read-only terminal (not reported, see section 10) |
| `OUTSIDE_ROOTS` (7) | path outside every root, or escaping its root (`..`, symlinks) |
| `ADAPTER_UNAVAILABLE` (8) | the agent CLI is not installed, or the adapter could not build its command |
| `DIRECTORY_BUSY` (9) | reserved; no longer sent (several agents may be pinned to one directory) |
| `PAIRING_FAILED` (10) | pairing code wrong, expired or used up |
| `UNSUPPORTED_PROTOCOL` (11) | reserved; not sent by v1 daemons |

### Handshake and liveness

| Request | Response | Notes and errors |
|---------|----------|------------------|
| `Ping` | `Pong` | Allowed before authentication. Never fails. |
| `PairRequest` | `PairResponse` | Section 7. `INVALID_ARGUMENT` (key size), `PAIRING_FAILED`, `UNAUTHENTICATED` on the local socket. |
| `AuthRequest` | `AuthResponse{device_name, addrs}` | Section 8. `UNAUTHENTICATED`, also on the local socket. |

### Daemon, adapters, roots

**`GetInfoRequest` → `GetInfoResponse`**: `server_id`, `server_name`,
`daemon_version`, `hostname`, `os` and `arch` (Go names: `linux`,
`darwin`, `amd64`, `arm64`), `started_at_ms` (Unix ms). No errors.

**`GetHostStatsRequest` → `GetHostStatsResponse{stats}`**: how the
daemon's machine is doing, read when asked. `HostStats` has `read_at_ms`,
`hostname`, `os_name` ("Ubuntu 24.04.1 LTS", "macOS 15.2"), `kernel`,
`cpu_model`, `cpus` (logical), `booted_at_ms`, the load averages `load1`,
`load5`, `load15`, and in bytes `memory_total`, `memory_available` (what
programs can still get without swapping), `swap_total`, `swap_used`.
`disks` are the filesystems of `/` (not on macOS, where it is the
read-only system volume), the home folder, the roots and the daemon's
own files, each once: `mount`, `total`, `used`, `available` (to users
other than root, as df's "Avail"; how full a disk is, as df shows it, is
`used / (used + available)`). What the OS does not tell is 0 or empty.
No errors. A daemon older than this message finds no request in it and
answers `INVALID_ARGUMENT` ("empty message").

**`UpdateRequest{check, install, set_auto, auto}` → `UpdateResponse{status}`**:
how the daemon keeps itself up to date. With no field set it only
reports. `check` looks for the newest release now; `install` looks and
installs it if it is newer, after which the daemon restarts on it once no
agent works (the connection closes then; reconnect). `set_auto` turns
automatic updates on or off (`auto`), saved in `config.toml`.
`UpdateStatus` has `version` (running), `auto`, `unsupported` (why this
daemon cannot update itself, e.g. a development build or an unwritable
binary; it then only looks), `latest` and `checked_at_ms` (Unix ms; empty
and 0 before the first look), `installed` (a newer version waiting for the
restart) and `error` (why the last look or install failed). A failed look
is reported in `error`, not as an Error. A daemon older than this message
answers `INVALID_ARGUMENT` ("empty message").

**`ListAdaptersRequest` → `ListAdaptersResponse`**: every registered
adapter (v1: `claude`, `codex`, `shell`), whether its CLI was found, its
path and version, `unavailable_reason` when not found, and
`capabilities`:

| Capability | claude | codex | shell |
|------------|--------|-------|-------|
| `activity_state` (hooks report WORKING / IDLE / NEEDS_INPUT) | yes | yes | no |
| `initial_prompt` (`RunAgentRequest.prompt` is used) | yes | yes | no |
| `resume` | no | no | no |
| `initial_images` (`RunAgentRequest.images` are used) | yes | yes | no |

Adapters that offer a choice of model list `models` (`id`, `label`, and
the `efforts` ids each runs at: none for a model without effort levels)
and `efforts` (`id`, `label`, least first), for `RunAgentRequest.model`
and `.effort`. Claude Code offers `opus`, `fable`, `sonnet` and `haiku` at
`low` to `max` and `ultracode`; Codex the models of its own
`models_cache.json`; the shell none.

Detection results are cached by the daemon. No errors.

**`ListRootsRequest` → `ListRootsResponse{roots, work_dir}`**: configured roots, each with
`name`, symlink-resolved absolute `path`, `adapters` (empty = all
allowed) and `trust`. With `trust`, the daemon answers the agent CLI's
"Do you trust this folder?" prompt for agents started in the root (see
[Agent state machine](#14-agent-state-machine)); a client should say so
when offering the option, since a trusted project may run its own hooks
and MCP servers. `work_dir` is the work folder (see `SetWorkDirRequest`).
No errors.

**`AddRootRequest{path, name, adapters, trust}` → `AddRootResponse{root}`**

- `path` must be absolute on the daemon host; it is stored
  symlink-resolved. `name` defaults to the folder's base name, made unique
  with `-2`, `-3`, ...
- Saved to `config.toml` and broadcast as `Event.roots_changed`.
- Errors: `INVALID_ARGUMENT` (relative path, not a directory, path already a
  root, name taken, name containing `/` or `\`); `NOT_FOUND` (path does not
  exist, or an unknown adapter id in `adapters`).

**`RemoveRootRequest{name}` → `RemoveRootResponse`**

- Running agents in that root keep running. Broadcast as
  `Event.roots_changed`.
- Errors: `NOT_FOUND` (no such root).

**`SettingsRequest{pull_on_start?}` → `SettingsResponse{settings}`**: the
daemon's settings (`Settings`), after changing the ones that are set in the
request; they are kept in `config.toml`. `pull_on_start`: an agent that
starts on a branch behind its remote is asked to pull first.

**`SetWorkDirRequest{path}` → `SetWorkDirResponse{work_dir}`**

- The work folder is where the projects live on the daemon host: pickers
  open there and new folders go there by default. It is not a root.
- `path` is absolute, or `~/...` in the daemon user's home; it is stored
  symlink-resolved as `work_dir` in `config.toml`. `""` goes back to the
  home directory, which `work_dir` then reports.
- Broadcast as `Event.roots_changed`.
- Errors: `INVALID_ARGUMENT` (relative path, not a directory);
  `NOT_FOUND` (path does not exist).

**`ListReposRequest{query}` → `ListReposResponse{repos, login, work_dir}`**

- GitHub repositories to start a project from, as the daemon host's
  GitHub CLI (`gh`) sees them, signed in as the daemon's user. `query`
  `""`: the repositories the account owns, collaborates on or sees through
  its organizations, most recently pushed first, at most 100. Otherwise a
  GitHub repository search (GitHub's search syntax), at most 30.
- Each `Repo` has `full_name` (`owner/name`), `description`, `private`,
  `fork`, `archived`, `pushed_at_ms`, `url` (its GitHub page), `can_push`
  (the account may push to it: a client may offer trust for it by
  default) and `local_path`: a folder on the host that already is a clone
  of it (a root, or `<work_dir>/<name>`; compared by the `origin` remote),
  `""` if none.
- `login` is the GitHub account; `work_dir` is where `CloneRepoRequest`
  clones by default.
- Errors: `ADAPTER_UNAVAILABLE` (`gh` not installed, or not signed in on
  the host); `INVALID_ARGUMENT` (query over 256 bytes, or what `gh`
  reported).

**`CloneRepoRequest{repo, path, trust, adapters}` → `CloneRepoResponse{root, existed}`**

- Clones `repo` (`owner/name`, or a github.com link to it or a page in it,
  https or ssh) with `gh repo clone`: `gh`'s credentials and git protocol;
  a fork gets its parent as the remote `upstream`. Git never prompts.
- `path` is absolute or `~/...`; `""` is `<work_dir>/<name>`, or, when
  the repository is already cloned there or as a root (any letter case),
  that folder. Folders leading to it are made. The clone goes into a
  hidden folder beside `path` and is moved into place once complete, so a
  failed or cut-off clone leaves nothing. It carries on (up to 10 minutes)
  when the client disconnects.
- The clone is added as a root with `trust` and `adapters` (as in
  `AddRootRequest`), broadcast as `Event.roots_changed`. When `path`
  already is a clone of the repository, nothing is cloned and `existed` is
  set; it becomes a root unless it is one (then `root` is that root, as
  it is).
- Errors: `INVALID_ARGUMENT` (not a GitHub repository, relative path,
  what `gh` reported); `ALREADY_EXISTS` (another folder, or a file, at
  `path`); `NOT_FOUND` (unknown adapter); `ADAPTER_UNAVAILABLE` (`gh` not
  installed or not signed in).

**`BrowseRequest{root, path, include_hidden}` → `BrowseResponse{root, path, entries}`**

- Lists the sub-directories of `root`/`path`. `path` is relative; `""` or
  `"."` is the root itself. Files are never listed.
- Entries are sorted by name, at most 2000. Hidden (`.`-prefixed) folders
  are skipped unless `include_hidden`. A symlink is listed only if it
  points to a directory inside the same root.
- `is_git_repo` is true for a work-tree root (a folder containing `.git`).
  `agent_count` counts live agents whose requested path is that folder or
  below it.
- The response `path` is normalized (`""` for the root, `/`-separated).
- Errors: `INVALID_ARGUMENT` (empty root, not a directory); `NOT_FOUND`
  (unknown root, missing directory); `OUTSIDE_ROOTS` (absolute path, `..`,
  or a symlink leaving the root).

### Agents

**`ListAgentsRequest{include_finished}` → `ListAgentsResponse{agents}`**:
live agents, plus finished ones (EXITED, FAILED) if `include_finished`.
Sorted by creation time. The daemon keeps the 200 most recent finished
agents. No errors.

**`RunAgentRequest` → `RunAgentResponse{agent}`**

Target, one of:

- `root` + `path` (relative inside the root; `""` is the root itself), or
- `absolute_path` (used when `root` is empty); the most specific root that
  contains it is chosen, or
- `clone_url`: a git repository the daemon clones (see `ISOLATION_CLONE`).
  `https://…`, `ssh://…`, scp-like `git@host:org/repo`, and the shorthands
  `owner/repo` (GitHub) and `host.tld/owner/repo` (https) are accepted;
  local paths, `file://` and other transports are refused. The daemon
  clones with its own git credentials. Roots do not apply.

The directory is fully symlink-resolved and must exist and lie inside the
root.

Isolation:

- `ISOLATION_UNSPECIFIED`: `WORKTREE` if the directory is inside a git
  repository and `default_isolation` in `config.toml` is not `"pinned"`,
  otherwise `PINNED`.
- `ISOLATION_PINNED`: run directly in the directory. Several agents may be
  pinned to the same directory; they share its files.
- `ISOLATION_WORKTREE`: the daemon creates a git worktree of the repository
  under `$FLEET_HOME/worktrees/<repo>-<hash>/<name>` on a new branch
  (`branch`, default `fleet/<name>`) and runs the agent in the same
  sub-directory of the worktree that was requested. `Agent.path` is the
  requested directory, `Agent.cwd` is the directory inside the worktree.
- `ISOLATION_CLONE`: only with `clone_url` (which implies it). The daemon
  clones the repository into `$FLEET_HOME/clones/<name>` (submodules are not
  cloned) and checks out `branch` (default `fleet/<name>`): the remote
  branch of that name if there is one, else a new branch from the default
  branch. `Agent.path` and `Agent.cwd` are the clone, `Agent.clone_url` the
  normalized URL.

Sandbox (`sandbox`):

- `SANDBOX_UNSPECIFIED`: `[sandbox] default` in `config.toml`, `NONE`
  unless set.
- `SANDBOX_NONE`: the agent runs on the daemon host.
- `SANDBOX_DOCKER`: the agent runs in a Docker container (the agent CLI
  comes from the image, not the host). The tmux pane runs `docker run -it`,
  so attaching, `SendText`, states and exit codes work as without a
  sandbox. The container sees only the agent's checkout at its host path
  (worktree, clone, or for `PINNED` the folder, or the whole repository
  when the folder is inside one), the repository's shared git directory
  (read-write, so the agent can commit; its `config` and `hooks` read-only),
  a persistent sandbox home directory, and a socket that only accepts hook
  events for this agent. Worktrees and clones of sandboxed agents are
  created under `[sandbox] dir` instead of `$FLEET_HOME`. Folder trust
  prompts are always pre-answered in a sandbox. The container is removed
  when the agent ends or is killed. `Agent.sandbox` is never
  `UNSPECIFIED`.

Other fields:

- `name`: optional; generated as `<adapter>-<folder>-<n>` when empty. Must
  be unique among live agents (and not equal a live agent's id). Cleaned
  like device names (64 bytes max).
- `prompt`: initial prompt, used when the adapter has `initial_prompt`.
- `images`: images (PNG, JPEG, GIF or WebP, up to 3.5 MiB each) attached
  to `prompt`, which they need; only for adapters with `initial_images`
  (`INVALID` otherwise). They are saved in the agent's state dir; Claude
  Code gets them as `@<path>` mentions appended to the prompt, Codex as
  `--image=<path>`. The whole request must still fit a frame (4 MiB).
- `model`, `effort`: optional model and reasoning effort, ids from
  `AdapterInfo.models` and `.efforts` (`model` may also be any name the
  CLI takes, such as `claude-opus-5-5`). Empty leaves them to the CLI's own
  settings. The adapter passes them on the command line (`--model` and
  `--effort`, `-m` and `-c model_reasoning_effort=…`), after `extra_args`.
- `extra_args`: appended to the agent CLI's command line, after the
  per-adapter `args` from `config.toml`.
- `secrets`: secrets to share with the agent before it starts, as
  `EditSecretsRequest.add` does; the lines that tell the agent about them
  (`EditSecretsResponse.text`) are appended to `prompt`, or go into the
  system prompt when there is no prompt. `Agent.secrets` lists their names
  from the first `agent_upserted` event on. Invalid ones fail the request
  (`INVALID_ARGUMENT`) before anything starts.
- `cols`, `rows`: initial terminal size, default 200x50, capped at 1000.

Behaviour:

- The agent is registered as `STARTING` right away (an `agent_upserted`
  event is broadcast), then the worktree and the tmux session are created.
  The response is sent once the session exists; the agent is then
  `RUNNING` (or already `IDLE`/`WORKING` if a hook arrived that fast).
- Starting continues even if the requesting client disconnects.
- If starting fails, the agent is removed again (`agent_removed` event) and
  the request fails. A start failure never leaves a `FAILED` agent; `FAILED`
  is for agents that die right after starting (section 14).

Errors: `NOT_FOUND` (unknown adapter, unknown root, missing directory);
`ADAPTER_UNAVAILABLE` (CLI not installed, or the adapter could not build its
command; for `SANDBOX_DOCKER`: Docker unreachable, image missing, or Docker
cannot mount `[sandbox] dir`; the clone failed); `INVALID_ARGUMENT` (no
target, `clone_url` together with a folder or a non-`CLONE` isolation,
unsupported `clone_url`, relative `absolute_path`, not a directory,
`WORKTREE` outside a git repository, `CLONE` without `clone_url`, invalid
name, unknown isolation or sandbox, worktree creation failed, a model or
effort the adapter does not offer);
`OUTSIDE_ROOTS`; `PERMISSION_DENIED` (adapter not allowed in that root);
`ALREADY_EXISTS` (name taken);
`INTERNAL` (tmux failed).

**`KillAgentRequest{agent, remove_worktree, force, forget}` → `KillAgentResponse{agent, worktree_kept, worktree_kept_reason}`**

- `agent` is an id or a name. Names prefer the live agent, then the newest
  finished one.
- A live agent's tmux session is killed (and its container removed, for
  `SANDBOX_DOCKER`). The agent becomes `EXITED` with detail `"killed"` (or
  the real exit status if it had already died).
  Killing a finished agent is allowed; it just does the worktree and forget
  steps.
- `remove_worktree`: also remove the agent's worktree (branch is kept) or
  clone. It is kept, with `worktree_kept = true` and a reason, if it has
  uncommitted changes, or for a clone, commits that are on no remote
  branch, unless `force` is set. `Agent.worktree` is the worktree or clone
  until it is removed, empty after.
- `forget`: remove the agent from history (`agent_removed` event).
- Errors: `INVALID_ARGUMENT` (empty `agent`, or the agent is busy starting
  or being killed; retry later); `NOT_FOUND`; `INTERNAL` (tmux failed).

**`SendTextRequest{agent, text, submit}` → `SendTextResponse`**

- Types `text` literally into the agent's terminal (tmux `send-keys -l`),
  then presses Enter if `submit`. Works without attaching; good for "send a
  prompt from the phone".
- Errors: `INVALID_ARGUMENT` (empty `agent`, agent not running);
  `NOT_FOUND`.

**`InterruptAgentRequest{agent}` → `InterruptAgentResponse{agent, interrupted}`**

- Interrupts the turn the agent is working on by pressing Esc in its
  terminal (Claude Code and Codex stop the turn and close the dialog they
  show), then waits up to 3 s for the transcript to record the
  interruption. No hook reports a turn interrupted while the model
  writes, so once the transcript does, the daemon makes the agent `IDLE`
  (an `agent_upserted` event) and `interrupted` is true. False: Esc was
  pressed but the turn may go on.
- Errors: `INVALID_ARGUMENT` (empty `agent`, agent not running, or not
  `WORKING` or `NEEDS_INPUT`: Esc twice at an idle Claude prompt opens its
  rewind menu); `NOT_FOUND`.

**`AttachImageRequest{agent, data}` → `AttachImageResponse{path}`**

- Attaches an image to the prompt the agent is composing, as if pasted:
  the daemon saves `data` in the agent's state dir and pastes the file's
  path, which Claude Code and Codex show as `[Image #n]`. It answers once
  the agent has taken the paste in (its screen changed and settled, at
  most 3 s), so a `SendTextRequest` sent after the response lands after
  the image. Send one request per image, then the text.
- `data`: PNG, JPEG, GIF or WebP (detected from the bytes), at most
  3.5 MiB, so a request fits a frame. `path` is on the daemon's host.
- Errors: `INVALID_ARGUMENT` (empty `agent`, agent not running, not an
  image, too large); `NOT_FOUND`.

**`MergePullRequestRequest{agent, pull_request, method, delete_branch}` →
`MergePullRequestResponse{pull_request}`**

- `Agent.pull_requests` lists the GitHub pull requests an agent created:
  the daemon reads the agent's transcript for a `gh pr create` (or a GitHub
  MCP tool named `…create_pull_request`) and takes the pull request URLs
  its output shows, also from transcripts written before the daemon
  looked. It looks up each one with the GitHub CLI (`gh`) on the daemon
  host, logged in as the daemon user: right away, then every minute while
  it is open and the agent runs, every 10 minutes after the agent ended,
  never once merged or closed. Each change comes as an `agent_upserted`
  event. `detail` says why a lookup failed (no `gh`, not logged in, no
  access); the rest is the last status seen: state, checks (with counts
  and the failed ones' names), review decision and reviewers
  (`PullReview`), size, commits, comments, labels, auto-merge and when it
  last changed on GitHub. A `gh` too old for a field leaves it out (and
  empty). The web dashboard looks up more on request (description,
  checks, files, commits, conversation: `GET /api/agents/{id}/pull`), not
  part of this protocol.
- This request merges one: `pull_request` is its URL or number, or empty
  for the agent's only open one. `method` `UNSPECIFIED` takes the first of
  `PullRequest.merge_methods` (squash, merge, rebase, as the repository
  allows), squash if those are unknown. A draft is marked ready for
  review first. `delete_branch` deletes the head branch on GitHub; the
  agent's local branch and worktree are not touched. The response is the
  pull request as looked up after merging. The daemon may take up to 90 s.
- Errors: `INVALID_ARGUMENT` (merged or closed already, a method the
  repository does not allow, several open pull requests and none named,
  or what GitHub refused: failing required checks, missing reviews,
  conflicts; the message is gh's); `NOT_FOUND` (agent, or no such / no
  open pull request); `ADAPTER_UNAVAILABLE` (no `gh` on the daemon host).

**`GitRequest{agent, action, pull_mode, from_base, force}` →
`GitResponse{status, output}`**

- `Agent.git` is the git state of the agent's checkout (its worktree,
  clone or pinned directory): branch, HEAD, upstream with `ahead` /
  `behind`, the remote's default branch (`base`, e.g. `origin/main`) with
  `base_ahead` / `base_behind` (empty when it is the upstream: then
  `default_branch` is set), uncommitted (`changed`) and conflicted
  files, an operation in progress, and when it was last fetched (a
  worktree's own fetches included). In a linked git worktree `main_dir`
  names the repository's main checkout (the repository itself if it is
  bare), whether the daemon made the worktree or the agent was started in
  one; it is empty in a main checkout. The daemon reads it every 20 s while
  the agent runs (no network: the counts are as of the last fetch) and on
  this request; each change comes as an `agent_upserted` event, which
  leaves `updated_at_ms` alone (agents in the same folder see each other's
  edits). Unset outside a git repository.
- `action`: `STATUS` (or `UNSPECIFIED`) reads it; `FETCH` fetches the
  upstream's remote (else `origin`); `PULL` fetches, then brings the
  upstream into the branch, or `base` with `from_base` or when the branch
  has no upstream: `pull_mode` `FF_ONLY` (default), `REBASE` or `MERGE`,
  all with `--autostash`. A merge or rebase that conflicts is aborted, so
  the checkout is as before. When the pull went through but the
  uncommitted changes conflict with it as they are put back, the request
  fails: the files with conflict markers show in `conflicts`, and the
  changes are also kept in `git stash`. `PUSH` pushes the branch to the
  same name on its remote and makes that its upstream; `force` uses
  `--force-with-lease`, and is refused for the remote's default branch.
  `status` is the checkout after the action, `output` git's last lines.
- Git runs on the daemon host as the daemon user, with their credentials,
  in its own session without a terminal: it never prompts, missing
  credentials fail. Actions on one checkout run one at a time.
- Errors: `INVALID_ARGUMENT` (pull while the agent, or another agent in
  the same checkout, is `WORKING`; detached HEAD, no remote, nothing to
  pull from, diverged for a fast-forward, conflicts, uncommitted changes
  that conflict with the pull, a rejected push, a force push to the
  default branch, or git's own message); `NOT_FOUND`;
  `ADAPTER_UNAVAILABLE` (no `git` on the daemon host).

**`SetNoteRequest{agent, note}` → `SetNoteResponse{agent}`**

- `Agent.note` is a note the user left on the agent ("customer is
  testing, keep it open"), for clients to show with it. This request sets
  it on a live or finished agent; an empty `note` clears it. The daemon
  trims it and keeps it with the agent across restarts. A change comes as
  an `agent_upserted` event; `updated_at_ms` stays as it was.
- Errors: `INVALID_ARGUMENT` (empty `agent`, more than 500 characters,
  not UTF-8); `NOT_FOUND`.
- `Agent.snoozed_until_ms` is until when the user put the agent aside (0
  if not): clients show it out of the way and tell the user nothing about
  it meanwhile; the agent itself works on. The dashboard sets it over its
  web API (`POST /api/agents/{id}/snooze`, `{"minutes": 120}`, 0 wakes
  it); there is no RPC for it. The daemon keeps it across restarts and
  sets it back to 0 once the time is up. Both changes come as
  `agent_upserted` events; `updated_at_ms` stays as it was.
- `Agent.pinned_at_ms` is when the user pinned the agent (0 if not):
  clients list it above the others, the last pinned first. The dashboard
  sets it over its web API (`POST /api/agents/{id}/pin`,
  `{"pinned": true}`; only a live agent can be pinned); there is no RPC
  for it. The daemon keeps it across restarts. A change comes as an
  `agent_upserted` event; `updated_at_ms` stays as it was.

- `Agent.model` is the model its session runs at, as the CLI's transcript
  last named it ("claude-opus-5-5", "gpt-6-luna"), else the one it was
  launched with or switched to ("opus"); empty while neither says, and for
  adapters without a choice of model. A change comes as an
  `agent_upserted` event; `updated_at_ms` stays as it was.

**`EditQueueRequest{agent, add | remove | paused}` → `EditQueueResponse{agent}`**

- `Agent.queue` are messages the user queued for a live agent, next
  first. The daemon types the next one into the agent's session (then
  Enter) once the agent is done with its turn: IDLE for a few seconds,
  no dialog, no usage limit, no workflow or subagent running in its
  background, and no dialog on its screen. Then it waits for that turn
  to end. A message is taken off the queue as it is typed in.
- `add` appends a message (trimmed; at most 10000 characters and 50
  messages); `remove` drops the message with that id; `paused` pauses or
  resumes the queue (`Agent.queue_paused`). `InterruptAgentRequest`
  pauses a queue that is not empty; an empty queue is never paused. The
  queue is kept across daemon restarts. A change comes as an
  `agent_upserted` event; `updated_at_ms` stays as it was.
- Errors: `INVALID_ARGUMENT` (empty `agent` or op, the agent is not
  running or its adapter reports no activity state, an empty or too long
  message, a full queue); `NOT_FOUND` (agent, or no message with that id).
- A queued message that another agent sent (`SendMessageRequest`) has
  `message` (its `BusMessage` id) and `from` (the sender's name, empty for
  a person); `reply` marks the answer to a message this agent sent, `from`
  then naming who answered. Its `text` is the bare message: the daemon
  types it wrapped in a `<fleet-message>` tag. Removing it fails the
  message.

**`EditSecretsRequest{agent, add, remove}` → `EditSecretsResponse{agent, text, paths}`**

- Shares secrets (an API key, a password, a credentials file) with an
  agent without putting them into its conversation. Each `Secret{name,
  value}` in `add` is written to a file of its own holding exactly
  `value`: `<state dir>/secrets/<name>`, mode 0600 in a 0700 folder. The
  state dir is `$FLEET_HOME/agents/<id>` (for a sandboxed agent, inside
  `[sandbox] dir`, mounted read-only into its container at the same
  path); the agent's session has the folder in `$FLEET_SECRETS`. A secret
  of the same name is replaced. `remove` deletes secrets by name first
  (unknown names are ignored).
- `name` is like an environment variable's: a letter or `_`, then letters,
  digits and `_`, at most 64 characters. `value` is bytes, 1 B to 64 KiB.
  At most 50 secrets per agent. `add` needs a live agent; `remove` also
  works on a finished one.
- Values never go into the agent's transcript, `Agent`, `agents.json`, a
  log or an event; only names do (`Agent.secrets`, sorted). The daemon
  deletes an agent's secrets when the agent ends, and with its state dir.
- `text` tells the agent about the secrets added, for the client to send
  or queue, alone or after a message of the user's (the request itself
  types nothing): a line `Secret <name>: <file>` for each, then one line
  asking the agent to use them where a command needs them
  (`"$(cat <file>)"`) without printing them, committing them or repeating
  them in the chat. `paths` are the files, in the order of `add`. Both are
  empty when nothing was added. A change comes as an `agent_upserted`
  event.
- Errors: `INVALID_ARGUMENT` (empty `agent`, neither `add` nor `remove`,
  a bad name, an empty or too large value, a name twice, too many
  secrets, the agent is not running); `NOT_FOUND`.

**`SendMessageRequest{from, to, text, start, new_agent, no_reply, machine}` → `SendMessageResponse{message, agent}`**

- Agents message each other through the daemon (`fleet msg`). `from` is
  the sending agent's id (`FLEET_AGENT_ID` in its session), empty for a
  person. The receiver is `to` (a live agent's id or name; else a root's
  name means that root's folder) or the folder in `start` (`root` +
  `path`, or `absolute_path`): the live agent whose `path` it is, other
  than the sender, or of several the one the sender last wrote to (else
  `INVALID_ARGUMENT` naming them). With none, or `new_agent`, the daemon
  starts one with `start`'s adapter (default: the sender's, else
  `claude`), name, model, effort, isolation, branch, sandbox and extra
  args, the message as its first prompt (or first queued message for
  adapters without one); `BusMessage.started` says so. Agents started for
  messages may start others only 3 deep (`PERMISSION_DENIED`).
- The message joins the receiver's queue (`Agent.queue`, see
  `EditQueueRequest`) and is typed in once it is done with its turn,
  wrapped as
  `<fleet-message id="…" from="<sender>" folder="…">text</fleet-message>`
  plus a line telling the model that its answer goes back. When the
  receiver is done with the turn the message started (IDLE for a few
  seconds, no background workflow or subagent), its last answer after the
  message in its transcript is the reply (`state` ANSWERED, `reply`). A
  receiver that ends first, or a message taken off its queue, fails it
  (FAILED, `state_detail`). With `no_reply`, the message is done once
  typed in.
- The reply goes to the clients waiting for it (`WaitMessageRequest`);
  with none, a sending agent gets it as a queued message (`reply`) typed
  in as `<fleet-message reply-to="…" from="<receiver>">`, a failure with
  `failed="true"`. Replies are never answered in turn.
- `machine` sends the message to an agent on another machine of the
  fleet, named as `fleet machines` lists it (its name, host name or id).
  `to` and `start` then name the receiver there; an `absolute_path` may
  start with `~/` for the home there. The daemon hands the message to that
  machine's daemon over the dashboards' link, signed with the fleet key
  (`POST /api/messages`, signed requests only), and keeps it too, with
  `to` empty, `to_name` the receiver there and `to_machine` that machine's
  name; `agent` in the response is the receiver there. That daemon
  delivers it as one sent there (`from` empty, `from_name` the sender,
  `from_machine` this machine's name; the wrapper gets
  `machine="<sender's machine>"`) and tells this one each change of its
  state (`POST /api/messages/<id here>/state`, retried with a growing
  pause while it cannot), so the reply goes to waiting clients or the
  sender's session as a local one does, wrapped with
  `machine="<receiver's machine>"`. An agent started there for the
  message counts the sender's depth. Errors there come back with that
  machine's name in front; `NOT_FOUND` also for an unknown machine,
  `INVALID_ARGUMENT` for this machine itself, `ADAPTER_UNAVAILABLE` when
  this machine's dashboard is off or the other is out of reach.
- Transcript parsers turn a `<fleet-message>` user turn into a `message`
  chat entry from the sender (`id` the message id; `text` "Reply" or
  "Failed" for replies), or a `user` entry for one a person sent.
- Errors: `INVALID_ARGUMENT` (empty, not UTF-8 or longer than 10000
  characters, to oneself, an ambiguous folder, a full queue, a receiver
  without activity state or, unless `no_reply`, without a transcript);
  `NOT_FOUND` (sender, agent or root, an ended agent); errors of
  `RunAgentRequest` when one is started. Refused on a sandboxed agent's
  hook socket.

**`WaitMessageRequest{id, timeout_ms}` → `WaitMessageResponse{message}`**

- Answers once the message is ANSWERED or FAILED, or after `timeout_ms`
  (0: no limit) with the message as it is then. It does not hold up the
  connection's other requests. While a client waits, the reply goes to it
  instead of into the sender's session; if the client leaves first, it
  goes there after all. Errors: `NOT_FOUND`.

**`ListMessagesRequest{agent, limit}` → `ListMessagesResponse{messages}`**

- The messages from or to `agent` (all if empty), newest first, at most
  `limit` (0: all). The daemon keeps the last 500, for 7 days. Errors:
  `NOT_FOUND` (agent).

**`ListTaskSourcesRequest{}` → `ListTaskSourcesResponse{sources}`**

- The task trackers the daemon takes work from (`[[tasks]]` in
  config.toml): `name`, `kind` ("rome"), `url`, `disabled`, the tracker
  account's handle (`account`, empty until it answered), the queue it
  receives from (`webhook`: Rome's pull webhook), the last error (`error`,
  empty while receiving works), `last_poll_ms` (the last answer of the
  queue), `max_agents`, `close_after_ms` (how long an agent whose tickets
  are all done stays idle before the daemon archives it, and after it the
  agents it started for messages; 0 when such agents stay open), how many
  of its agents are busy (`working`), the
  batches received whose work is not done (`in_flight`), the keys of the
  tickets waiting for an agent (`waiting`), and its projects (`key`, the
  resolved folder `path`, `adapter`, and `error` when its tickets cannot
  start). After the projects of config.toml come the ones set up on the
  tracker (Rome's agent setup: people filled in their folder there) and not
  mapped in config.toml, with `tracker` set: their folder, or in `error`
  what is missing.

**`SetupTaskSourceRequest{source, quiet_minutes, max_minutes}` → `SetupTaskSourceResponse{webhook, created}`**

- Creates the source's queue, unless the tracker account has one
  (`created` false). For Rome that is a pull webhook of the account: format
  batch, `only_mine`, the events the daemon acts on, the mapped projects,
  collected delivery with `quiet_minutes` and `max_minutes` (0 for Rome's
  defaults). `source` may be empty when there is one.
- Errors: `NOT_FOUND` and `UNAVAILABLE` as for `StartTaskRequest`;
  `INVALID_ARGUMENT` (the tracker refused it, or its kind cannot create a
  queue).

**`EditTasksRequest{add_source | remove_source | map_project | unmap_project | set_option}` → `EditTasksResponse{sources, note}`**

- Changes `[[tasks]]` in config.toml; the daemon saves it and applies it
  at once. A source whose connection changed (`url`, its token,
  `webhook`, `disabled`) restarts, a new one starts, a removed one stops
  (its leased batches go back to the tracker once their lease runs out),
  and other changes apply to the next agents it starts. `sources` are the
  sources afterwards, as `ListTaskSourcesRequest` reports them.
- `add_source{name, kind, url, token_file | token_env, webhook}`: the
  token must be readable by the daemon; it never travels itself.
- `map_project{source, key, path, root, adapter, model, effort, isolation,
  sandbox, instructions, args, set_args}` maps a project to a folder or
  changes its mapping: fields left unset stay as they are; set ones (also
  to "") replace them, and `args` only with `set_args`. A new mapping
  needs `path` (absolute) or `root` (with `path` inside it); the folder
  must be inside a root.
- `set_option{source, key, values}`: `key` is one of url, token_file,
  token_env, webhook, disabled, max_agents, close_after (a duration such
  as "1h", or "off"), adapter, model, effort, isolation, sandbox, args,
  instructions; no value unsets it, only `args` takes several.
- Mapping and unmapping a project, and setting `webhook`, bring the
  queue's projects in line with the mapped ones, unless it carries every
  project; `note` says what happened, or why it could not.
- Errors: `NOT_FOUND` (no such source, an unknown adapter);
  `OUTSIDE_ROOTS`-like failures and every other invalid edit are
  `INVALID_ARGUMENT`, and leave config.toml as it was.

**`StartTaskRequest{source, key}` → `StartTaskResponse{agent}`**

- Starts an agent on ticket `key` now, as if it had just been assigned to
  the tracker account, ignoring `max_agents`; returns the live agent that
  already works it, if any. `source` may be empty when there is one.
- `Agent.task` (`source`, `kind`, `key`, `title` and `url` of the first
  ticket, `keys` of all of them in the order worked) is set on agents the
  daemon started for tickets, by this request or from a batch of the
  queue.
- A project mapped in config.toml starts in its folder; one set up on the
  tracker in the folder people filled in there.
- Errors: `NOT_FOUND` (no such source, none set up); `INVALID_ARGUMENT`
  (no key, its project is mapped to no folder and not set up on the
  tracker, several sources and none named); `UNAVAILABLE` (the source is disabled, has no token, or the
  tracker refuses it); the errors of `RunAgentRequest`.

**`EndTaskSessionRequest{agent, source}` → `EndTaskSessionResponse{agent}`**

- Ends the session of `agent` (ID or name) on the task tracker now (Rome:
  `POST /me/sessions/end` with the agent ID, the session its heartbeats
  name): its open ship asks are withdrawn and its ship grants stop
  counting. The fleet session goes on; the daemon sends it no heartbeat
  until it has new work (its next turn, a ticket linked), which starts a
  new session on the tracker. `source` is used for an agent linked to no
  ticket, and may be empty when there is one. No open session on the
  tracker is no error.
- The daemon ends a linked session on its own once it is idle with every
  ticket done (Rome's done category, Cancelled included), when it ends
  (archived after `close_after`, killed, its tmux session gone), and when
  it is unlinked from its last ticket.
- Errors: `NOT_FOUND` (no such agent or source); `INVALID_ARGUMENT` (the
  tracker cannot end sessions: another kind, or a Rome without the
  route); `UNAVAILABLE` (the source is disabled or has no token);
  `INTERNAL` (the tracker failed).

`Agent.title` is what the conversation is about, for clients to list
sessions by: the title the agent CLI gave it (Claude Code writes one into
its transcript; the latest counts), else the start of the first message
(its first sentence, at most 80 characters; slash commands and upload
lines, `Video: …` and `PDF: …`, skipped), empty before any message. The daemon reads it from the
transcript with the pull requests, also from transcripts written before
it looked. A change comes as an `agent_upserted` event; `updated_at_ms`
stays as it was.

**`BoardRequest{from, op}` → `BoardResponse`** (field 90 of both messages)

- The fleet's board: projects, and threads of messages, some of them
  tasks, kept by one machine in `board.db` and shared by all. `from` is
  the asking agent's id (`FLEET_AGENT_ID` in its session), empty for a
  person. The daemon asked fills in `actor` (what a client sets there is
  ignored) and passes the request to the machine that keeps the board.
  `BoardResponse.you` is who it counted as.
- `op`: `status` (who keeps it, its revision, task counts, the machines
  with their roots and agents, the blocked tasks), `keep` (this machine
  keeps the board from now on; refused to agents),
  `projects`, `edit_project`, `list`, `read`, `post` (a thread, a reply, a
  task or a plan of tasks), `edit`, `task` (a `BoardAction` on a task) and
  `wait`. `sync` and `started` are between daemons only.
- Messages and threads are numbered from one count; a thread's id is its
  first message's. `read`, `post` with `thread` and `wait` take any
  message's id for its thread; `task` takes the task's own.
- `status` with `after_rev`, `task` CLAIM with id 0 and `wait` hold the
  answer up to `timeout_ms`. Send a request with a long timeout on a
  connection of its own.
- `BoardTaskRequest.assign` and `BoardTaskSpec.assign`: `machine:root`,
  `machine:root/path`, `machine:/absolute/path` (an empty machine is the
  asker's), an agent's name or id, `agent@machine`, a root's name, `me`,
  or empty for anyone.
- Agents hear of it through their queue (`Agent.queue`), typed in as
  `<fleet-message id="…" from="board" task="<thread>" no-reply="true">`.
- `file` (`BoardFileRequest`) lists, adds, fetches and removes files kept
  for a thread or a project. A request carries one piece of a file: `PUT`
  sends at most 2 MiB at the offset reached so far (the first names the file
  and its size, at most 100 MiB, the others its `id`), `GET` answers with
  the piece that starts at `offset` in `BoardResponse.data`. Uploads with
  neither thread nor project are taken by `PostBoardRequest.files`, and are
  dropped after an hour otherwise. `read` and `claim` list the usable files
  in `BoardThread.files`.
- `progress` (`BoardProgressRequest`) lists, sets and removes the cards of
  the Progress page. `SET` takes one name (case does not matter) and changes
  only the gauges it brings, by label; one with an empty value is dropped,
  `replace` drops those not named. A gauge without a `kind` stays as it was
  drawn, or gets the one that fits its value; the board reads `done` and
  `total` of bars, rings and steps from it. Agents set any card, and remove
  their own and those of agents that no longer run. `BoardStatus.progress`
  counts the cards.
- Between daemons the request goes over the dashboards' link as JSON,
  signed with the fleet key: `POST /api/board/call` to the board's machine,
  or, from one that cannot reach it, through the long poll that machine
  holds there (`POST /api/board/relay`, answers to
  `/api/board/relay/<call>`). `GET /api/board/keeper` tells who keeps it.
  Told twice, the machine told last does.
- Browsers send `POST /api/board` with a `BoardRequest` as JSON (admin
  only); the WebSocket's `board` message says how the board stands and when
  to read it again (`rev`).
- Errors: `NOT_FOUND` (no board yet, no such project, thread, task,
  machine or agent; nothing to claim); `INVALID_ARGUMENT` (what the
  message says, among it unread replies on `COMPLETE`);
  `PERMISSION_DENIED` (another one holds the task, starts too deep, a
  sandboxed agent); `UNAVAILABLE` (the board's machine is out of reach).

**`SubscribeRequest` → `SubscribeResponse`**, then pushed events. See
section 12.

### Terminal

See section 13 for the flow.

| Request | Response | Errors |
|---------|----------|--------|
| `AttachRequest{agent, cols, rows, read_only}` | `AttachResponse{agent_id}` | `INVALID_ARGUMENT` (empty agent, agent not running); `NOT_FOUND`; `ALREADY_EXISTS` (already attached to it on this connection) |
| `TerminalInput{agent_id, data}` (id 0) | none | none reported |
| `TerminalResize{agent_id, cols, rows}` (id 0) | none | none reported |
| `DetachRequest{agent_id}` | `DetachResponse` | `NOT_FOUND` (not attached on this connection) |

### Devices

**`CreatePairingCodeRequest{ttl_seconds}` → `CreatePairingCodeResponse{code, expires_at_ms, server_id}`**:
`ttl_seconds` 0 means 300, anything larger is cut to 300. Invalidates any
earlier code. Show `code` and `server_id` (the fingerprint) to the user.
No errors.

**`ListDevicesRequest` → `ListDevicesResponse{devices}`**: paired devices
with `paired_at_ms`, `last_seen_at_ms` (updated on every authenticated
request), and `connected` (has an authenticated connection right now). No
errors.

**`RevokeDeviceRequest{device}` → `RevokeDeviceResponse`**

- `device` is a full device id, a unique id prefix of at least 6 hex
  digits, or a device name.
- The device is deleted and all its connections are closed after the
  response is sent. A device may revoke itself.
- Errors: `NOT_FOUND`.

### Local only

**`HookEvent` → `HookResponse`**: sent by `fleet hook` from inside an
agent's process tree. On TLS it fails with `UNAUTHENTICATED`. Clients never
send it. With `wait` set (`fleet hook --wait`), a hook that asks the user
something the dashboard can answer (Claude's `AskUserQuestion`) gets its
response only once the question is answered on the dashboard, answered in
the terminal, or gone; `output` is what the hook prints for the agent CLI.

## 12. Events (Subscribe)

```
Client                                  Daemon
  |-- {id:7, subscribe} ------------------>|
  |<- {id:7, subscribe: SubscribeResponse}-|
  |<- {id:0, event: agent_upserted A} -----|   snapshot: one per known agent,
  |<- {id:0, event: agent_upserted B} -----|   live and finished, by creation time
  |<- {id:0, event: snapshot_done} --------|
  |<- {id:0, event: agent_upserted B'} ----|   live changes from here on
  |<- {id:0, event: roots_changed} --------|
  |<- {id:0, event: agent_removed "a1b2c3"}|
```

- `agent_upserted`: the full `Agent` whenever anything about it changes
  (state, detail, exit code, session id, attached clients). Replace your
  copy by `id`; do not merge fields.
- `agent_removed`: the agent id; it was forgotten, trimmed from history, or
  its start failed.
- `roots_changed`: the full new root list and the work folder after
  `AddRoot` / `RemoveRoot` / `SetWorkDir` / `CloneRepo`.
  Roots are **not** part of the snapshot: call `ListRootsRequest` once
  after subscribing.
- The snapshot includes finished agents (the same set as
  `ListAgentsRequest{include_finished: true}`). Filter in the UI.
- A repeated `SubscribeRequest` on the same connection gets a new
  `SubscribeResponse`, keeps the single event stream, and queues a fresh
  snapshot plus `snapshot_done` on it. Use this to resynchronize.
- Events may arrive before the response of the request that caused them.
  For example, the `STARTING` upsert of a new agent usually arrives before
  `RunAgentResponse`. Always key by agent id.
- **Keep reading.** Each subscriber has a buffer of (number of agents +
  256) events. A client that falls further behind is dropped, and the
  **whole connection is closed**. Reconnect and subscribe again.
- There is no unsubscribe; close the connection.

## 13. Terminal streaming

Attaching starts a real tmux client on the daemon host, inside a PTY of the
requested size, attached to the agent's session. Its output is streamed to
you as raw terminal bytes, exactly what a terminal emulator would receive
(`TERM=xterm-256color`: UTF-8, escape sequences, alternate screen, colors,
mouse modes). Feed them unmodified into a terminal emulator:
[SwiftTerm](https://github.com/migueldeicaza/SwiftTerm) on Apple platforms,
or libghostty.

```
Client (terminal connection)                       Daemon
  |-- {id:1, auth ...} / response --------------------->|
  |-- {id:2, attach{agent:"api-fix", cols:120,          |
  |          rows:40, read_only:false}} --------------->|  tmux attach in a PTY
  |<- {id:2, attach{agent_id:"a1b2c3"}} ---------------|
  |<- {id:0, terminal_output{a1b2c3, bytes}} ----------|  full redraw first,
  |<- {id:0, terminal_output{a1b2c3, bytes}} ----------|  then live output
  |-- {id:0, terminal_input{a1b2c3, "ls\r"}} --------->|  keystrokes
  |-- {id:0, terminal_resize{a1b2c3, 100, 30}} ------->|  window resized
  |-- {id:3, detach{a1b2c3}} ------------------------->|
  |<- {id:0, terminal_closed{a1b2c3, "detached"}} -----|
  |<- {id:3, detach{}} --------------------------------|
```

Rules:

- `AttachRequest.agent` is an id or a name. Use the returned `agent_id` in
  every later terminal message. No `TerminalOutput` is sent before the
  `AttachResponse`.
- `cols` and `rows` 0 mean 200x50; values are capped at 1000.
- tmux redraws the whole screen when a client attaches and after a resize,
  so the first output gives you the current screen. There is no separate
  scrollback transfer; tmux keeps 50000 lines of history in the session,
  reachable with tmux copy mode inside the stream.
- `TerminalOutput.data` chunks are at most 32 KiB and may split UTF-8 and
  escape sequences anywhere. Terminal emulators handle this; do not decode
  chunks as strings.
- `TerminalInput.data` is what the user typed, as bytes (Enter is `\r`).
  Keep chunks at or below 32 KiB, like the Go client. Input to a read-only
  attachment is dropped silently.
- `TerminalResize` changes the PTY size. The tmux option `window-size
  latest` makes the agent's window follow the most recently active client,
  so when several clients with different sizes watch the same agent, the
  one that last typed or resized wins. Send a resize whenever your view
  changes size; `cols` or `rows` of 0 are ignored.
- `read_only: true` attaches a tmux client with `-r`: you see everything and
  cannot type.
- One attachment per agent per connection (`ALREADY_EXISTS` otherwise). One
  connection can hold attachments to several agents.
- `TerminalClosed{agent_id, reason}` is pushed exactly once when an
  attachment ends: `"detached"` after your `DetachRequest` (sent before the
  `DetachResponse`), `"terminal ended"` when the tmux client exited for
  another reason, typically because the agent exited and its session was
  cleaned up. When the connection closes, its attachments end silently.
- Detaching or disconnecting never stops the agent. Use
  `KillAgentRequest` for that.
- `Agent.attached_clients` counts every tmux client on the session (fleet
  attachments and `tmux attach` on the server), refreshed about every
  second.

**Use one connection per open terminal**, plus one control connection for
requests and events. Each connection authenticates on its own (with a new
nonce). Reasons:

- Requests on a connection run one at a time (section 10). A `RunAgent` on
  the same connection would freeze typing for seconds.
- A busy terminal fills the connection, which can make an event subscriber
  on it fall behind and get the connection closed (section 12).
- Closing a terminal is then just closing its connection.

SwiftTerm wiring (macOS):

```swift
import SwiftTerm

final class AgentTerminalController: NSViewController, TerminalViewDelegate {
    let terminal = TerminalView(frame: .zero)
    let conn: FleetConnection        // dedicated connection, already authenticated
    var agentID = ""

    func start(agent: String) async throws {
        terminal.terminalDelegate = self
        let t = terminal.getTerminal()
        let resp = try await conn.call {
            $0.attach = .with { $0.agent = agent; $0.cols = UInt32(t.cols); $0.rows = UInt32(t.rows) }
        }
        agentID = resp.attach.agentID
        // In FleetConnection.dispatch: .terminalOutput(o) ->
        //     terminal.feed(byteArray: ArraySlice(o.data))   // any thread, not from a delegate callback
    }

    func send(source: TerminalView, data: ArraySlice<UInt8>) {
        conn.post { $0.terminalInput = .with { $0.agentID = agentID; $0.data = Data(data) } }  // id 0
    }

    func sizeChanged(source: TerminalView, newCols: Int, newRows: Int) {
        conn.post { $0.terminalResize = .with {
            $0.agentID = agentID; $0.cols = UInt32(newCols); $0.rows = UInt32(newRows) } }
    }

    func setTerminalTitle(source: TerminalView, title: String) {}
    func hostCurrentDirectoryUpdate(source: TerminalView, directory: String?) {}
    func scrolled(source: TerminalView, position: Double) {}
    func requestOpenLink(source: TerminalView, link: String, params: [String: String]) {}
    func clipboardCopy(source: TerminalView, content: Data) {}
    func rangeChanged(source: TerminalView, startY: Int, endY: Int) {}
}
```

`conn.post` stands for "send with id 0, no reply expected".

## 14. Agent state machine

```
                RunAgent
                   │
                   ▼
              ┌──────────┐  start failed: agent removed (agent_removed),
              │ STARTING │  RunAgent returns an error
              └────┬─────┘
                   │ tmux session created
                   ▼
              ┌──────────┐
              │ RUNNING  │  no hook has reported yet (or the adapter has none)
              └────┬─────┘
                   │ hooks (adapters with activity_state)
                   ▼
   ┌─────────┐  ◀──────▶  ┌──────┐  ◀──────▶  ┌─────────────┐
   │ WORKING │            │ IDLE │            │ NEEDS_INPUT │
   └─────────┘  ◀───────────────────────────▶ └─────────────┘
        │  any live state
        ▼
   process ended / killed / session gone
        │
        ├── exit status != 0 or signal, within ~3 s of start ──▶ FAILED
        └── otherwise ────────────────────────────────────────▶ EXITED
```

- Live states: `STARTING`, `RUNNING`, `WORKING`, `IDLE`, `NEEDS_INPUT`.
  Final states: `EXITED`, `FAILED`. A final state never changes again.
- Hooks can move a live agent between `RUNNING`, `WORKING`, `IDLE` and
  `NEEDS_INPUT` in any order. They can never end an agent: only tmux decides
  that. `state_detail` carries a short hint, such as the tool waiting for
  permission (`NEEDS_INPUT`) or the last API error.
- Adapter mappings in v1:
  - **claude**: `SessionStart` → IDLE; `UserPromptSubmit`, `PreToolUse`,
    `PostToolUse`, `PermissionDenied` → WORKING; `PermissionRequest` →
    NEEDS_INPUT; `Notification` → IDLE for the "waiting for your input"
    notice, ignored for permission prompts (`PermissionRequest` reports
    them), otherwise NEEDS_INPUT; `PostToolUseFailure` → IDLE if it was an
    interrupt, else WORKING; `Stop`, `StopFailure` → IDLE.
    NEEDS_INPUT opens a dialog for the tool call it asks about (and the
    subagent asking, if any). Only later hooks of that call close it, or
    the end of the turn or subagent: tool calls go on meanwhile, in
    parallel or in background subagents. Subagents' hooks never set the
    agent's own state. While several dialogs are open, `state_detail`
    describes the oldest, which is the one on screen. Some dialogs close
    without a hook (a refused permission fires none): the daemon drops
    them once the agent's screen shows no dialog, and the agent returns to
    the state its own hooks last reported.
    A permission dialog's hook waits for the user's decision (as does
    the hook of an `AskUserQuestion` dialog, answered in the dashboard's
    question form): meanwhile the tool call is listed in
    `Agent.permissions` (`PermissionRequest`: the tool, a summary, the
    file or address, what it runs or changes, and what "always allow"
    would add from now on, in the CLI's own `permission_suggestions`).
    The dashboard answers it over its web API (`POST
    /api/agents/{id}/permit`: allow, allow always, or deny with a
    message for the agent); there is no RPC for it. The dialog stays open
    in the terminal meanwhile, and whichever answers first wins. The
    request goes from the list once its hook ends: answered, the dialog
    gone, or the daemon restarted (the dialog is then answered in the
    terminal). The web stream sends requests in short (id, tool,
    summary): what a call writes may be secret, and viewing needs no
    token.
  - **codex**: `SessionStart` → WORKING (IDLE after `/clear`);
    `UserPromptSubmit`, `PreToolUse`, `PostToolUse` → WORKING;
    `PermissionRequest` → NEEDS_INPUT; `Stop` → IDLE; legacy `notify`
    turn-complete → IDLE, approval → NEEDS_INPUT.
  - **shell**: no hooks; stays `RUNNING`.
- **Startup dialogs.** Claude Code and Codex ask whether to trust a folder
  the first time they run there, and Codex may ask to review hooks. No hook
  fires until the user answers in the terminal. The daemon recognizes these
  dialogs on screen during the first two minutes after start and reports
  `NEEDS_INPUT` with a `state_detail` such as `"Claude asks whether to
  trust this folder; answer in its terminal"`. When the dialog goes away
  the agent returns to `RUNNING` until its hooks report more. The client
  should offer to attach. In roots with `trust` the folder trust dialog
  does not appear. A CLI whose dialog text changed shows `RUNNING` while it
  waits, so a client should still present `RUNNING` of an
  `activity_state` adapter as "running, may be waiting in the terminal".
- The daemon checks tmux every second. When the agent process ends, the
  daemon records its exit and kills the session:
  - `EXITED`, `has_exit_code = true`, `exit_code` = the status, detail
    `"exited with status N"`. A process killed by signal N reports
    `exit_code = 128 + N` and detail `"killed by signal N"`.
  - `FAILED` instead, if it ended with a non-zero status or a signal
    within about 3 s of starting. `state_detail` then holds the last lines
    of its terminal output (up to 20 lines, 2000 bytes), usually the error
    message.
  - `EXITED` with detail `"killed"` after `KillAgentRequest`, `"session
    disappeared"` if the tmux session vanished without an exit status (for
    example killed by hand), or `"session disappeared while the daemon was
    stopped"`. No exit code in these cases.
- Agents survive a daemon restart and are re-adopted with the same id; the
  client just reconnects.
- `updated_at_ms` changes on every upsert. `session_id` is the agent CLI's
  own session id where known (Claude: set at launch; Codex: from hooks).
- `tmux_session` is `fleet-<id>` on the daemon's tmux socket (`tmux -L
  fleet` by default). On the server, `tmux -L fleet attach -t fleet-<id>`
  attaches directly.

## 15. Connection rules and limits

| Rule | Value |
|------|-------|
| Max frame | 4 MiB; 64 KiB until paired or authenticated |
| TLS handshake timeout | 15 s |
| Time allowed to pair or authenticate after the handshake | 60 s, then the connection is closed |
| Unauthenticated TLS connections at a time | 64; more are closed immediately |
| Failed `PairRequest`/`AuthRequest` per connection | the 3rd failure gets its `Error` and then the connection is closed; each failure is delayed about 300 ms |
| `AuthRequest` for an unknown device | `Error{UNAUTHENTICATED}` and the connection is closed at once |
| Failed attempts per pairing code | 5, across all connections; then the code is invalid |
| Pairing code lifetime | at most 300 s |
| Subscriber backlog | number of agents + 256 events, then the connection is closed |
| Terminal output chunk | at most 32 KiB |
| Terminal size | default 200x50, capped at 1000x1000 |
| Finished agents kept | 200 most recent |
| Revoked device | all its connections are closed; a connection that authenticated concurrently is closed on its next request |
| Daemon shutdown | every connection is closed; agents keep running |

`PairRequest` and `AuthRequest` on the local socket fail with
`UNAUTHENTICATED` because they are not allowed on that transport.

## 16. Worked examples

### 16.1 First launch: discover and pair

1. `NWBrowser` finds `studio` with TXT `v=1`, `id=3b4405b1be5c9a1f...`.
2. The user picks it and types the code `abcd-efgh` shown by `fleet pair`
   on the server. `normalizeCode` gives `ABCDEFGH`.
3. Connect with `fleetParameters(pin: nil, ...)`. The verify block records
   `fp`.
4. Receive `ServerHello`. Check `protocol_version == 1` and
   `server_id == fp.hex`.
5. Show `3b44 05b1 be5c 9a1f ...` and ask: "Does this match the fingerprint
   on the server?". Abort unless the user confirms.
6. Send:
   ```
   ClientMessage {
     id: 1
     pair { device_name: "Flo's MacBook", device_public_key: <32 B>,
            proof: HMAC-SHA256("ABCDEFGH", "fleet-pair-v1" || fp || pub),
            device_platform: "macOS 26.0" }
   }
   ```
7. Receive `ServerMessage{id: 1, pair: {device_id, server_proof, server_id,
   server_name}}`. Verify `server_proof`. Store `{server_id, device_id,
   name, address}`.
8. The same connection is now authenticated. Continue with 16.2 step 3.

### 16.2 Normal session: dashboard

1. Connect with `fleetParameters(pin: stored.serverID, ...)` to the stored
   address; on failure browse for a service with that TXT `id`.
2. Receive `ServerHello`, check it, send `AuthRequest` (section 8), receive
   `AuthResponse`.
3. `{id:2, subscribe}`, then read the snapshot until `snapshot_done`, and
   show the agent list.
4. `{id:3, list_roots}` and `{id:4, list_adapters}` for the "new agent"
   sheet; `{id:5, browse{root: "code", path: ""}}` for the folder picker.
5. Keep reading events; ping every 30 s.

### 16.3 Start an agent and open its terminal

On the control connection:

```
-> {id:6, run_agent{adapter:"claude", root:"code", path:"api",
                    prompt:"fix the flaky test", cols:120, rows:40}}
<- {id:0, event{agent_upserted{id:"a1b2c3", name:"claude-api-1", state:STARTING, ...}}}
<- {id:0, event{agent_upserted{id:"a1b2c3", state:RUNNING, cwd:"/home/flo/.fleet/worktrees/api-1f2e3d4c/claude-api-1",
                               isolation:WORKTREE, branch:"fleet/claude-api-1", ...}}}
<- {id:6, run_agent{agent{id:"a1b2c3", state:RUNNING, ...}}}
<- {id:0, event{agent_upserted{id:"a1b2c3", state:WORKING, ...}}}     # from Claude's hooks
```

Then open a second connection, authenticate, and attach:

```
-> {id:2, attach{agent:"a1b2c3", cols:120, rows:40}}
<- {id:2, attach{agent_id:"a1b2c3"}}
<- {id:0, terminal_output{agent_id:"a1b2c3", data:<VT bytes>}}  ... feed into SwiftTerm
-> {id:0, terminal_input{agent_id:"a1b2c3", data:"y"}}
```

When the user closes the terminal window, close that connection (or send
`DetachRequest` first). The agent keeps running.

### 16.4 Send a prompt without attaching

```
-> {id:9, send_text{agent:"claude-api-1", text:"now run the tests", submit:true}}
<- {id:9, send_text{}}
```

### 16.5 Stop an agent and clean up its worktree

```
-> {id:10, kill_agent{agent:"a1b2c3", remove_worktree:true}}
<- {id:0, event{agent_upserted{id:"a1b2c3", state:EXITED, state_detail:"killed"}}}
<- {id:10, kill_agent{agent{...EXITED...}, worktree_kept:true,
         worktree_kept_reason:"worktree has uncommitted changes (use force to remove it anyway)"}}
```

Ask the user, then retry with `force: true`, or leave the worktree for them
to commit.

## 17. Test vectors

These values are asserted by `TestProtocolVectors`
(`internal/identity/vectors_test.go`) and `TestFrameVectors`
(`internal/wire/vectors_test.go`). All byte values are hex.

### Inputs

| Name | Value |
|------|-------|
| code (as typed) | `ABCD-EFGH` (also `abcd efgh`, `AB-CD-EF-GH`) |
| normalized code / HMAC key | `ABCDEFGH` = `4142434445464748` |
| look-alike check | `0I1L-OOAB` normalizes to `011100AB` |
| `fp` (fake certificate SHA-256) | `000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f` |
| Ed25519 seed (private key, 32 B; CryptoKit `rawRepresentation`) | `a0a1a2a3a4a5a6a7a8a9aaabacadaeafb0b1b2b3b4b5b6b7b8b9babbbcbdbebf` |
| `ServerHello.nonce` | `404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f` |

### Outputs

| Name | Value |
|------|-------|
| device public key | `4fd099ccd47d7893dfe9ec24414ecb0d9b5420232aad30d91c465be33cbe65c4` |
| device id | `a18112b0b7b4225ff30527e0f7cf7a1e` |
| pair MAC input (`"fleet-pair-v1" \|\| fp \|\| pub`) | `666c6565742d706169722d7631` `000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f` `4fd099ccd47d7893dfe9ec24414ecb0d9b5420232aad30d91c465be33cbe65c4` |
| `PairRequest.proof` | `69d5f9d7bb63848f45ed99cb5d05b3d77a4782452df8f1fbd8417de0d512aebf` |
| `PairResponse.server_proof` | `a6bc3eaf7fd3f1df1f6929e408676c03ca15ddf2e8a4d445ff3cc9f72f55d0c3` |
| auth message (77 bytes) | `666c6565742d617574682d7631` `404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f` `000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f` |
| Ed25519 signature (RFC 8032, deterministic) | `6ee459e68222c2c84442f826baad8ea9b87208b0284344ac4ca211e74bc1e3828ebf12494e4908f9b3000864d72ee98df2e7c28689c4342585e10bf0ac4cdf0d` |

(The multi-part values are one byte string, split at the `||` boundaries
for readability.)

In a Swift unit test, check the public key, device id, proofs and auth
message bytes for equality. For the signature, check that
`publicKey.isValidSignature(vectorSignature, for: authMessage)` is true and
that your own signature also verifies. Do not compare your signature
bytes: CryptoKit on Apple platforms may randomize Ed25519 signatures.

```swift
func testVectors() throws {
    let seed = Data(hex: "a0a1a2a3a4a5a6a7a8a9aaabacadaeafb0b1b2b3b4b5b6b7b8b9babbbcbdbebf")
    let key = try Curve25519.Signing.PrivateKey(rawRepresentation: seed)
    let pub = key.publicKey.rawRepresentation
    XCTAssertEqual(pub.hex, "4fd099ccd47d7893dfe9ec24414ecb0d9b5420232aad30d91c465be33cbe65c4")
    XCTAssertEqual(Data(SHA256.hash(data: pub)).prefix(16).hex, "a18112b0b7b4225ff30527e0f7cf7a1e")

    let fp = Data(0x00...0x1f)
    let nonce = Data(0x40...0x5f)
    let code = try XCTUnwrap(normalizeCode("ABCD-EFGH"))
    XCTAssertEqual(pairMAC("fleet-pair-v1", code: code, fp: fp, pub: pub).hex,
                   "69d5f9d7bb63848f45ed99cb5d05b3d77a4782452df8f1fbd8417de0d512aebf")
    XCTAssertEqual(pairMAC("fleet-pair-server-v1", code: code, fp: fp, pub: pub).hex,
                   "a6bc3eaf7fd3f1df1f6929e408676c03ca15ddf2e8a4d445ff3cc9f72f55d0c3")

    var msg = Data("fleet-auth-v1".utf8); msg.append(nonce); msg.append(fp)
    let sig = Data(hex: "6ee459e68222c2c84442f826baad8ea9b87208b0284344ac4ca211e74bc1e382"
                      + "8ebf12494e4908f9b3000864d72ee98df2e7c28689c4342585e10bf0ac4cdf0d")
    XCTAssertTrue(key.publicKey.isValidSignature(sig, for: msg))
    XCTAssertTrue(key.publicKey.isValidSignature(try key.signature(for: msg), for: msg))
}
```

(`Data(hex:)` is a small helper you write yourself.)

### Frames

| Message | Frame bytes |
|---------|-------------|
| `ClientMessage{id: 1, ping: {}}` | `00000004` `08016200` |
| `ClientMessage{id: 0, terminal_input: {agent_id: "a1b2c3", data: "ls\r"}}` | `00000010` `ca020d0a0661316232633312036c730d` |

The first 4 bytes are the big-endian length. In the second frame, `ca02`
is the tag of field 41 (`terminal_input`) and `id` 0 is not encoded at all.

## 18. Client checklist

- [ ] Browse `_fleet._tcp`, require TXT `v=1`, key servers by TXT `id`.
- [ ] TLS 1.3, no chain validation, pin SHA-256 of the leaf DER; keep the
      observed `fp` per connection.
- [ ] Check `ServerHello.protocol_version == 1` and `server_id == hex(fp)`.
- [ ] Pairing: normalize the code locally, have the user confirm the
      fingerprint before sending the proof, verify `server_proof` before
      storing the pin.
- [ ] Device key in the Keychain (this device only); servers stored with
      server id, device id, name, last address.
- [ ] Non-zero request ids; `TerminalInput`/`TerminalResize` with id 0 and
      no reply expected.
- [ ] Separate connections for control/events and for each terminal.
- [ ] Read continuously; reconnect and resubscribe when dropped.
- [ ] Unknown device on auth: treat as unpaired. Certificate changed: show
      an explicit error, never re-pin silently.
- [ ] Unit tests against the vectors in section 17.
