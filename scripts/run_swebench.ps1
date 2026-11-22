# Build Go Code, solve SWE-bench instances, and analyze traces (PowerShell).
#
# Usage:
#   .\scripts\run_swebench.ps1 baseline
#   .\scripts\run_swebench.ps1 optimized
#   .\scripts\run_swebench.ps1 eval
#
# Environment variables: CONFIG, DATASET, INSTANCES, LIMIT, MODEL_NAME,
# PREDICTIONS, TRACES, EVAL=1.

param(
    [Parameter(Position = 0)]
    [ValidateSet("baseline", "optimized", "eval")]
    [string]$Mode = "optimized"
)

$ErrorActionPreference = "Stop"

$Config = if ($env:CONFIG) { $env:CONFIG } else { "configs/local.example.json" }
$Dataset = if ($env:DATASET) { $env:DATASET } else { ".gocode/swebench_verified.jsonl" }
$Instances = if ($env:INSTANCES) { $env:INSTANCES } else { "" }
$Limit = if ($env:LIMIT) { $env:LIMIT } else { "0" }
$ModelName = if ($env:MODEL_NAME) { $env:MODEL_NAME } else { "goc-sonnet" }
$Predictions = if ($env:PREDICTIONS) { $env:PREDICTIONS } else { ".gocode/predictions-$Mode.jsonl" }
$Traces = if ($env:TRACES) { $env:TRACES } else { ".gocode/traces/$Mode" }

go build -o bin/goc.exe .

if ($Mode -eq "eval") {
    .\bin\goc.exe eval -config $Config -predictions $Predictions `
        -run-id "goc-$Mode" -report ".gocode/eval-$Mode.md"
    exit $LASTEXITCODE
}

$common = @(
    "swebench",
    "-config", $Config,
    "-policy", $Mode,
    "-dataset", $Dataset,
    "-limit", $Limit,
    "-predictions", $Predictions,
    "-traces", $Traces,
    "-model-name", "$ModelName-$Mode",
    "-resume"
)
if ($Instances -ne "") {
    $common += @("-instances", $Instances)
}
& .\bin\goc.exe @common
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

.\bin\goc.exe analyze -traces $Traces -out ".gocode/report-$Mode.md"

if ($env:EVAL -eq "1") {
    .\bin\goc.exe eval -config $Config -predictions $Predictions `
        -run-id "goc-$Mode" -report ".gocode/eval-$Mode.md"
}
