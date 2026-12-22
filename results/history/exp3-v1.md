# Experiment 3: lowering reserved memory

**Build decision: NO-GO.**

Prototype controller, 4 runs per arm, median [min-max]. Design and rules: `experiments/exp3.py`.

| Arm | Reserved, MiB | Used, MiB | Resizes | OOM kills | Restarts | Failed requests |
|---|---|---|---|---|---|---|
| fixed | 768 [768-768] | 414 [397-453] | 0 [0-0] | 0 | 0 | 0 |
| usage-default | 655 [646-666] | 425 [412-436] | 273 [256-293] | 0 | 0 | 0 |
| usage-tuned | 419 [401-428] | 161 [160-161] | 50 [49-53] | 0 | 4 | 10 |
| aware-default | 478 [422-507] | 159 [158-160] | 37 [37-37] | 0 | 4 | 10 |

- R1: aware-default clearly below fixed, no OOM kills or restarts: **fails**
- R2: aware-default clearly below usage-default: **passes**
- R3: aware-default clearly below usage-tuned: **fails**

**Why it failed.** Every resized pod was killed once, about 91 s in. The raw series shows the limit had
already grown back to 768 MiB in time. One poll later the controller shrank it again, mid-burst,
because its 15 s history did not contain the new peak yet. The prototype had no cooldown after growth.
Version 2 adds one.
