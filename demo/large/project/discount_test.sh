got=$(sh checkout.sh 100)
[ "$got" = 90 ] || { echo "an order of 100 costs $got, want 90"; exit 1; }
