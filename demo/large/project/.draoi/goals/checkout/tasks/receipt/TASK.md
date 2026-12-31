---
check: sh receipt_test.sh
expect_failure: want 'Price 100
proof:
  - receipt_test.sh
owns:
  - receipt.sh
depends_on:
  - discount
  - shipping
---
Make receipt.sh print the price of an order and what there is to pay.
