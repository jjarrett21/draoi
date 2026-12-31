---
check: sh discount_test.sh
expect_failure: want 90
proof:
  - discount_test.sh
owns:
  - rules/discount.sh
---
Orders of 100 or more get 10 off.
