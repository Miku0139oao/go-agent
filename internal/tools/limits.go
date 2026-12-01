package tools

// maxSpillableToolOutput is the last-resort in-tool output guard. The agent
// loop spills oversized output to <home>/tmp before it reaches the
// transcript, so this bound only protects memory against pathological
// commands; it must stay far above the loop's 16 KB spill threshold.
const maxSpillableToolOutput = 8 * 1024 * 1024
