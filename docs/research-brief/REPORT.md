# Research brief on task completion time

Does the candidate workflow save an average of at least five minutes per task
relative to the baseline? The probe uses five minutes as the decision threshold
before calculating the result.

## Data and method

The SwarmOS documentation example uses eight hand-authored synthetic task pairs.
Each run ID identifies two illustrative timings for the same task, in minutes.
The [CSV](observations.csv) has SHA-256 revision
`5ed779f3debcc4a0f0ac259c0831d4304baa59131de1b5787ee5febdbdef4aaa`,
recorded in [the checksum manifest](SHA256SUMS). Use the [analysis script](analyze.py)
from the same checkout as this report.

Subtract the candidate time from the baseline time within each pair, then give
each pair equal weight in the arithmetic mean. The range and sample standard
deviation describe the spread across the eight pairs.

## Results

<!-- BEGIN GENERATED ANALYSIS -->
| Run | Baseline (min) | Candidate (min) | Savings (min) |
| --- | ---: | ---: | ---: |
| 01 | 21 | 20 | 1 |
| 02 | 25 | 23 | 2 |
| 03 | 23 | 20 | 3 |
| 04 | 28 | 24 | 4 |
| 05 | 27 | 22 | 5 |
| 06 | 26 | 20 | 6 |
| 07 | 31 | 24 | 7 |
| 08 | 30 | 22 | 8 |

Savings by run (one # per minute)

```text
01  #
02  ##
03  ###
04  ####
05  #####
06  ######
07  #######
08  ########
```

- Sample size: 8 pairs
- Mean savings: 4.5 minutes
- Observed range: 1 to 8 minutes
- Sample standard deviation: 2.45 minutes
<!-- END GENERATED ANALYSIS -->

## Decision and follow-up

**No-go for adoption.** The mean savings of 4.5 minutes fall below the
predeclared five-minute threshold. Individual savings span that threshold.
The eight synthetic pairs illustrate the method. They provide no estimate of
real-world savings or how much those savings might vary across a team.

To reconsider adoption, collect fresh paired timings on representative real
tasks, with comparable conditions and alternating workflow order to reduce
practice effects. Choose the tasks and sample size before measuring, keep the
five-minute mean savings threshold, and report the paired spread. Reconsider
if the new mean meets the threshold and the analysis explains how much the
savings vary across tasks.
