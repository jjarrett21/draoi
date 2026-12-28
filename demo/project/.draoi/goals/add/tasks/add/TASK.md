---
check: sh add_test.sh
expect_failure: want 5
proof:
  - add_test.sh
owns:
  - add.sh
---
Make add.sh print the sum of its two arguments.
