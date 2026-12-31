# Prints what an order costs: its price, changed by each rule in rules/ in turn.
# A rule gets the price and the total so far, and prints the new total.
total=$1
for rule in rules/*.sh; do
	[ ! -f "$rule" ] || total=$(sh "$rule" "$1" "$total")
done
echo "$total"
