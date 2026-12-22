# Experiment 3: lowering reserved memory

**Build decision: GO.**

Prototype controller, 4 runs per arm, median [min-max]. Design and rules: `experiments/exp3.py`.

| Arm | Reserved, MiB | Used, MiB | Resizes | OOM kills | Restarts | Failed requests |
|---|---|---|---|---|---|---|
| fixed | 768 [768-768] | 410 [397-433] | 0 [0-0] | 0 | 0 | 0 |
| usage-default | 761 [754-761] | 428 [420-435] | 22 [22-22] | 0 | 0 | 0 |
| usage-tuned | 460 [447-482] | 170 [168-172] | 12 [11-13] | 0 | 0 | 0 |
| aware-default | 456 [444-477] | 197 [195-210] | 9 [9-9] | 0 | 0 | 0 |
| aware-request | 444 [444-445] | 195 [193-202] | 9 [9-9] | 0 | 0 | 0 |

- R1: aware-default clearly below fixed, no OOM kills or restarts: **passes**
- R2: aware-default clearly below usage-default: **passes**
- R3: aware-default clearly below usage-tuned: **fails**
