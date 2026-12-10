# SIPREC Signaling Server

**Disabled by default.** Set `ingest.siprec.enable` to `true` to start the listener.

Homer includes a **Signaling SRS** (SIPREC Session Recording Server) per RFC 7865/7866. It terminates SIPREC INVITE dialogs, parses `application/rs-metadata+xml`, answers with `recvonly` SDP, and writes signaling to `hep_proto_1_siprec`.

## Configuration

```json
"ingest": {
  "siprec": {
    "enable": true,
    "bind_ip": "0.0.0.0",
    "advertise_ip": "203.0.113.10",
    "sip_port": 5062,
    "transports": ["udp", "tcp"],
    "require_siprec": true,
    "user_agent": "homer-siprec-srs",
    "node_id": "homer",
    "max_sessions": 10000
  }
}
```

Set `advertise_ip` to the address SRC/SBC must reach for SIP and SDP.

`max_sessions` (default 10000) is the number of recording sessions kept between INVITE and BYE. An INVITE for a new session over the limit is answered with `503` and `Retry-After: 60`; re-INVITEs of open sessions are still answered. When the table is full, sessions that saw no request for 24 hours are dropped, and so are sessions whose INVITE was not acknowledged with an ACK within two minutes. An INVITE body over 256 KiB is answered with `413`.

The listener has no authentication: it answers any host that can reach `sip_port`. Restrict that port to your SRC/SBC addresses with a firewall.

## Storage

Table: `{lake_name}.main.hep_proto_1_siprec`

- `session_id`: primary `sipSessionID` from rs-metadata (falls back to SIP Call-ID)
- `payload`: full SIP message text
- `data_extra`: JSON with participants, streams, recording metadata, `sip_call_id`

## Protocol Search

Default mapping profile **siprec** (`hepid` 1, alias `SIPREC`) is seeded for Protocol Search.

## Correlation

SIPREC rows correlate to normal SIP calls when `session_id` matches Call-ID or `sipSessionID` from metadata. Use Protocol Search on profile `siprec` or join on `session_id`.

## Limitations

This SRS does **not** record RTP to disk. It is intended for signaling and metadata capture inside Homer. For full media recording use a dedicated SRS (e.g. [siprec](https://github.com/adubovikov/siprec)) and optionally forward signaling via HEP.
