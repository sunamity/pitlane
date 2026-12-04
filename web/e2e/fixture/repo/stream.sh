#!/bin/sh
# Prints a numbered, coloured line every half second for a few minutes: a job to watch live.
i=1
while [ "$i" -le 600 ]; do
  printf '\033[32m✓\033[0m step %d of 600\n' "$i"
  i=$((i + 1))
  sleep 0.5
done
