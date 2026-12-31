---
check: sh shipping_test.sh
expect_failure: want 45
proof:
  - shipping_test.sh
owns:
  - rules/shipping.sh
---
Orders under 100 pay 5 for shipping.
