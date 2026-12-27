---
title: MartLLM
description: Track available, held, and total MartLLM prepaid credit.
---

# MartLLM

Set `MARTLLM_API_KEY` to enable auto-detection, or add a `martllm` account with that API key environment variable in Settings.

OpenUsage reads [MartLLM's balance endpoint](https://martllm.com/docs/media) once per poll. The dashboard shows available credit, credit held for in-progress requests, and total credit, all in USD. The available balance is flagged below $1 and marked limited at $0 or below.
