got=$(sh checkout.sh 40)
[ "$got" = 45 ] || { echo "an order of 40 costs $got, want 45"; exit 1; }
