got=$(sh receipt.sh 100)
[ "$got" = "Price 100, to pay 90" ] || { echo "the receipt says '$got', want 'Price 100, to pay 90'"; exit 1; }
