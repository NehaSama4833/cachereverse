#!/bin/sh
# prefix-bounded at several load factors, with prefix-greedy (no limit) beside
# it. The settings alternate within each seed, so that anything that drifts
# over the half hour touches them all. Takes the same LLAMA_SERVER and MODEL as
# route.py.
#
# experiments/load_factor.sh OUTPUT.jsonl
set -eu
out=$(realpath -m "$1")
cd "$(dirname "$0")/.."
part=$(mktemp)
trap 'rm -f "$part"' EXIT
: > "$out"
for seed in 1 2 3; do
	for f in 1.25 1.5 2 3 none; do
		echo "== load factor $f"
		if [ "$f" = none ]; then
			RATES=3 SEEDS=$seed POLICIES=prefix-greedy experiments/route.py "$part"
		else
			LOAD_FACTOR=$f RATES=3 SEEDS=$seed POLICIES=prefix-bounded experiments/route.py "$part"
		fi
		cat "$part" >> "$out"
	done
done
