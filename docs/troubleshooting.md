# Troubleshooting

Every error prints a code like `E014`. Find it below. The full list is in
[Usage → Exit codes](usage.md#exit-codes).

First step for any connection problem: run `fsend doctor`. It says what
fails and how to fix it.

## Connecting

### Can't reach the server (`E001`)

- Check your internet connection.
- Your own server? Check it: `curl https://your-server/health`.
- Try another server: `fsend --connect default` goes back to the public
  one.

A sender that loses the server keeps retrying. Receivers on the same
network can still connect, because they don't need the server.

### The server's certificate isn't trusted (`E047`)

Usually a Wi-Fi login page (hotel, café) or a company proxy. Open any
website to sign in, or try another network.

### The code doesn't work (`E002`, `E003`, `E004`)

| Code | Meaning | Fix |
|---|---|---|
| `E004` | Not a valid code. | Re-type it. Codes are 16 or 32 Crockford characters (`0-9`, `A-Z` without `I`, `L`, `O`, `U`); old 10-letter codes are rejected — if the sender is on an older fsend, run `fsend --update` there. |
| `E002` | No sender is waiting on it. | Check for typos, or ask the sender to run again. Late receivers on an already-paired/confirmed/expired slot also get `E002`; both sides must run compatible protocol 5 builds ([compatibility](compatibility.md)). |
| `E003` | Code conflict, or another fsend on this device is already receiving it. | Ask the sender for a new code, or wait for the local receiver to finish. |
| `E065` | The pairing session changed state (requeued or expired mid-setup). | Retry while the sender is running; otherwise ask for a new code. |

### No receiver within an hour (`E007`, sender)

Run the send again for a new code.

### Too old for the server (`E060`)

The error tells you how this installation updates: `fsend --update` for a
self-managed install, the Homebrew command for a Homebrew install, or the
release page for a `.deb`/`.rpm`/`.apk` package. The other side needs a
[compatible version](compatibility.md) too. (`fsend --update` itself refuses
a managed install with the right command.)

### The server is too old (`E064`)

Update the server to the protocol 5 release (`docker compose pull && docker
compose up -d` for the included Compose setup), or switch servers with
`fsend --connect <host:port>`.

### Can't reach the other side (`E014`)

Neither a direct connection nor the relay worked.

- The other side may have stopped or lost its network.
- The server may have its relay turned off.
- Your own server? Check that port **443/UDP** is open
  ([Self-hosting](self-hosting.md#troubleshooting)).

Run `fsend doctor` on both machines.

### The network blocks UDP (`E042`)

fsend switches to the relay over TCP on its own. `E042` means that
failed too.

- Try another network. A phone hotspot usually works.
- Your own server? Update it: the TCP fallback needs a recent version.

### Couldn't verify the other side (`E022`)

Almost always a mistyped code or password. Check both and try again. It
can also mean someone tampered with the connection, or a sender claimed
no password when the receiver expected one, and fsend refused to
continue. If you were told to use a password, pass it on the receiver.

### Connection dropped (`E029`, `E020`)

Run the same command again on the same device. The transfer
[resumes](usage.md#resuming-an-interrupted-transfer) where it stopped.

### Same network, but the transfer goes through the server

The route shows `direct over internet` or `relay over internet` instead of `local network`. Run
`fsend doctor` on the **sending** machine:

- **`firewall` shows `!`:** the firewall blocks fsend. The row prints
  the fix ([details](usage.md#the-firewall-check)). On Windows, this
  usually means the "allow access?" prompt was cancelled once.
- **`firewall` has no mark:** doctor couldn't read the rules. Run
  `sudo fsend doctor`.
- **`route` shows `!`:** a VPN or policy route (such as Cloudflare WARP's
  Include mode) sends a LAN address through a tunnel instead of your LAN
  interface. Doctor names the address and interface. Exclude your local
  network from the VPN's split tunnel, or disconnect the VPN for the
  transfer.
- **Everything else passes:** something between the devices blocks them,
  such as Wi-Fi client isolation (guest networks). Try another network or
  a cable. To check a specific device, run `ip route get <other-device-ip>`
  (or `route get` on macOS): it should name your LAN interface, not a
  tunnel such as `tun0`, `utun` or `CloudflareWARP`.

### "Stopped: too many wrong password attempts" (E046)

The receiver entered three wrong passwords for this transfer. Run
`fsend` again for a fresh code and password, and share them only with
the receiver. Wrong codes do not trigger this cap; they only fail the
handshake and are bounded by timeouts, requeues, and rate limits.

## Passwords

| Code | Meaning | Fix |
|---|---|---|
| `E021` | Wrong transfer password. | Use the sender's password. |
| `E031` | The transfer needs a password. | Receive with `--password`, or set `FSEND_PASSWORD`. |
| `E028` | The server needs a password. | `fsend --connect host:443,<password>` ([Self-hosting](self-hosting.md#require-a-password-optional)). |

`--password` protects one transfer. A server password protects a
self-hosted server.

## Files

### No input to answer the prompt (`E024`, receiver)

The receive ran without a terminal (cron, CI, `ssh -T`) and without
`--yes`, so nobody could accept. Nothing was declined: the sender is
still waiting. On the same device, run `fsend --yes <code>`.

### Differing files were kept (`E013`)

Some files already existed with different contents, and `--yes` kept
yours. Everything else arrived. The summary says it in one line:

```text
  Accepting (--yes)
! Kept 2 files of yours that differ · 39 up to date · nothing saved
  Run again with --overwrite to replace them, or --rename to keep both. [E013]
```

- To replace them: receive again with `--overwrite`.
- To keep both: receive again with `--rename`.

Choosing "skip them" at the prompt yourself exits 0, not 13.

### Some files were skipped (`E050`)

```text
✓ Saved 2 of 3 files to ~/Downloads/
! 1 file was skipped:
    proj/locked.txt — the sender could not read it
✗ Some files were skipped — everything else arrived. [E050]
```

Both sides list each skipped file and why. Fix the cause and send again;
files that arrived aren't sent twice.

| Reason | Fix |
|---|---|
| The sender couldn't read it | Fix its permissions on the sender. |
| A broken symlink in the folder | Fix or remove the link, or use `--exclude`. |
| Two names the receiver's disk treats as one (`Report.pdf`, `report.pdf`) | Rename one on the sender. |
| A name the receiver can't create (`aux.c` on Windows, over 255 bytes) | Rename it, or send an archive. |
| A file appeared at the destination meanwhile | Receive again to choose what to do. |

### Too many files (`E051`)

The limit is 4,000,000 files and folders. Send in parts, or as an
archive: `tar c dir | fsend --as dir.tar`.

### File arrived corrupted (`E011`)

fsend refused to keep a file that didn't match its hash. Send it again.

### Unsafe path rejected (`E012`)

A file tried to write outside the target folder. Nothing was written
there. fsend is protecting you.

### Stopped on a symlink (`E036`, sender)

The link is broken, unreadable or loops. Fix it, or skip it with
`--exclude`. A broken link inside a folder is skipped instead (`E050`).

## Performance

The route is named once before the transfer starts (`local network`,
`direct over internet`, or `relay over internet via <server>`), on the
sender's connected line and in the receiver's incoming block.

- **`relay over internet`:** the data goes through the server, so its
  bandwidth is the limit. It's used only when no direct path exists.
- **Relay over TCP:** on networks that block UDP. Slower still.
- **`local network`, but slow:** the sender's firewall may block TCP on
  fsend's port, so it uses the slower QUIC route. `fsend --debug` on the
  receiver shows `route: TCP` or `route: QUIC`. Run `fsend doctor` on
  the sender.
- **The slower side's connection** limits a direct transfer.
- **Disk or CPU:** many small files, `--checksum`, and resuming all
  read from disk.

## Anything else

### Unexpected error (`E099`)

A bug. Run again with `--debug` and
[open an issue](https://github.com/polius/fsend/issues) with the output.

### Could not save your config (`E062`)

The config folder is not writable, or the disk is full. Check the folder
named in the error, fix its permissions, or remove the old config file
and run `fsend --connect <host:port>` again.

### Starting over

- Back to the public server: `fsend --connect default`.
- Which server am I using: `fsend --connect`.
- Remove fsend: `fsend --uninstall`.
