#!/data/data/com.termux/files/usr/bin/bash
# Termux:Boot starts this when the phone boots.
# Install: mkdir -p ~/.termux/boot && cp boot-lastmile.sh ~/.termux/boot/ && chmod 700 ~/.termux/boot/boot-lastmile.sh
termux-wake-lock
nohup "$HOME/lastmile/lastmile-probe.sh" run >/dev/null 2>&1 &
