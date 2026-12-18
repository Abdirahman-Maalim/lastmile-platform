# Setting up a probe phone

A probe is a cheap Android phone (Tecno or Infinix is fine) with one or two SIMs, kept on charge somewhere with good signal. It runs a small script in Termux that reports every SMS it receives, plus its battery, signal and clock.

## 1. Install the apps

Install from **F-Droid**, not the Play Store. The Play Store builds are outdated and do not work together with the others.

- Termux
- Termux:API
- Termux:Boot

Open Termux:Boot once after installing it, so Android allows it to run at boot.

## 2. Install the tools

In Termux:

```sh
pkg update && pkg upgrade
pkg install termux-api curl jq openssl-tool coreutils procps
termux-setup-storage   # not strictly needed, but avoids permission prompts later
```

When asked, allow Termux:API to read and send SMS (Android settings → Apps → Termux:API → Permissions → SMS). Sending is used for self-tests, where our phones text each other; put the SIMs on an SMS bundle.

## 3. Phone settings

- Battery: set Termux, Termux:API and Termux:Boot to **Unrestricted / No restrictions**. Turn off any "battery saver", "app freezer" or "auto-clean" feature for them (Tecno and Infinix ship these).
- Date and time: set to automatic (network time).
- Keep the phone on charge. Turn off auto-updates for the OS.
- Use a screen lock PIN. If the phone is lost, revoke it at once (step 7).

## 4. Register the phone on the server

On the server:

```sh
lastmile admin probe create --name nairobi-1 --town Nairobi
lastmile admin sim add --probe <PROBE_ID> --slot 0 --network safaricom --msisdn 07XXXXXXXX --owner personal --registration-ref <SIM registration note>
# second SIM, if any:
lastmile admin sim add --probe <PROBE_ID> --slot 1 --network airtel --msisdn 07XXXXXXXX
```

The probe token is printed once. You put it on the phone next.

## 5. Install the script

Copy `lastmile-probe.sh`, `boot-lastmile.sh` and `config.env.example` to the phone (over USB, or with `curl` from a specific commit's raw file URLs, not from a branch), then check them against `SHA256SUMS` from the same commit:

```sh
sha256sum -c SHA256SUMS
```

Every line must say `OK`. CI keeps `SHA256SUMS` in step with the scripts. Then:

```sh
mkdir -p ~/lastmile ~/.config/lastmile ~/.termux/boot
mv lastmile-probe.sh ~/lastmile/ && chmod 700 ~/lastmile/lastmile-probe.sh
mv config.env.example ~/.config/lastmile/config.env
nano ~/.config/lastmile/config.env      # fill in server, token and device name
chmod 600 ~/.config/lastmile/config.env
mv boot-lastmile.sh ~/.termux/boot/ && chmod 700 ~/.termux/boot/boot-lastmile.sh
```

## 6. Check it: the Day 2 test

```sh
~/lastmile/lastmile-probe.sh doctor
```

This prints the field names of the latest SMS (never the contents), battery, signal, whether the server is reachable, and the buffer size.

**For a dual-SIM phone**, send one SMS to each SIM, then look at the field names:

1. If you see a field such as `sim_slot`, `slot` or `subscription_id`, set `LASTMILE_SLOT_FIELD` to it in `config.env` and run `doctor` again. It then shows that field's value for the last 5 messages.
2. If the values are 0 and 1 and match the SIM each message went to, you are done.
3. If they are other numbers (subscription IDs, often 1 and 2, or larger), map them with `LASTMILE_SLOT_MAP`, for example `1:0,2:1`.
4. If there is no such field, this phone cannot say which SIM received a message. Use one SIM per phone. The server never guesses: messages without a slot on a dual-SIM phone are kept aside, not counted.

Then start it: `~/lastmile/lastmile-probe.sh once` for one round, then reboot the phone. Termux:Boot starts the script, and the heartbeat should appear on the server within a minute (`lastmile admin probe list`).

## 7. If a phone is lost or stolen

```sh
lastmile admin probe revoke --id <PROBE_ID>
```

The token stops working at once and the phone's SIMs are retired, so no tests use them. Then block the SIMs with the network.

The buffer is encrypted, but its key is stored on the same phone. That protects against casual browsing and backups, not against someone who has the phone unlocked. This is why the screen lock and quick revocation matter. Buffered events are only messages received in the last few minutes while offline, and one-time codes in them are short-lived.

## What the script does and does not do

- On first run it starts **after** the newest SMS already on the phone, so old messages are never uploaded.
- It reads new SMS, saves each as an encrypted file, sends them in batches and deletes each file only when the server confirms it or rejects it for good. Rejections that can succeed later (such as a wrong phone clock) are kept and retried. Offline periods lose nothing, and resending never creates duplicates.
- If anything fails (no SMS permission, a full disk), it stops and retries, rather than skipping messages.
- Message text that anyone can choose by sending an SMS never passes through the shell.
- It sends self-test SMS only in the exact lastmile format, only to Kenyan mobile numbers, at most `LASTMILE_MAX_SELFTESTS_PER_HOUR` an hour, and, if you set `LASTMILE_SELFTEST_ALLOWLIST`, only to your own SIMs. Even a compromised server cannot make it text freely.
- It never writes message text or the token to its log (`~/.local/state/lastmile/probe.log`).
- It only talks to your server, over https.
