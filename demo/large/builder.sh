# The scripted builder. $1 is the number of the attempt. Which task it is shows in the
# tests: a task starts with its own and those of the tasks that are done.

# Waits until Draoi has printed a line that starts with $1, so that every run of the demo
# goes the same way. Gives up after some minutes.
wait_for() {
	tries=0
	until grep -qs "^$1" "$DEMO/run.log"; do
		tries=$((tries + 1))
		[ "$tries" -lt 3000 ] || { echo "Draoi never printed: $1"; exit 1; }
		sleep 0.1
	done
}

if [ -f receipt_test.sh ]; then
	echo 'echo "Price $1, to pay $(sh checkout.sh "$1")"' > receipt.sh
	echo "receipt.sh prints the price and what there is to pay."
elif [ ! -f shipping_test.sh ]; then
	wait_for '\[shipping\] Attempt 1'
	echo 'if [ "$1" -ge 100 ]; then echo $(($2 - 10)); else echo "$2"; fi' > rules/discount.sh
	echo "Orders of 100 or more get 10 off."
elif [ "$1" = 1 ]; then
	wait_for '\[discount\] Done'
	echo 'if [ "$2" -lt 100 ]; then echo $(($2 + 5)); else echo "$2"; fi' > rules/shipping.sh
	echo "Shipping costs 5 if the total so far is under 100."
else
	echo 'if [ "$1" -lt 100 ]; then echo $(($2 + 5)); else echo "$2"; fi' > rules/shipping.sh
	echo "Shipping now looks at the price before the discount."
fi
