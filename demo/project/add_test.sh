for pair in "2 3 5" "10 7 17"; do
	set -- $pair
	got=$(sh add.sh "$1" "$2")
	[ "$got" = "$3" ] || { echo "add $1 $2: got '$got', want $3"; exit 1; }
done
