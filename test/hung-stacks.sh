#!/usr/bin/env bash
# The kernel stacks of the test processes that still run (their names end in .test), and of the threads that wait in
# the kernel (D), with what they wait in: a FUSE mount that doesn't answer shows here. For CI, where sudo needs no
# password.
ps -eLo pid,tid,stat,wchan:32,comm | awk 'NR == 1 || $3 ~ /D/ || $5 ~ /\.test$|fusermount/'
for p in $(ps -eo pid=,comm= | awk '$2 ~ /\.test$|fusermount/ {print $1}'); do
	echo "==== $p $(cat "/proc/$p/comm" 2>/dev/null)"
	for t in /proc/"$p"/task/*; do
		echo "-- ${t##*/} $(cat "$t/comm" 2>/dev/null) $(grep State "$t/status" 2>/dev/null)"
		sudo cat "$t/stack" 2>/dev/null
	done
done
