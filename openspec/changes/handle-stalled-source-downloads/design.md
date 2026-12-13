# Design

The worker starts a per-attempt idle watchdog before issuing the source GET. It records progress when response headers arrive and whenever the body reader receives bytes. If two minutes pass without progress, the watchdog cancels only that attempt's request context with a distinct cause, allowing `net/http` to unblock the pending request or body read.

Stalls share the existing three-failure budget for incomplete source transfers. The worker retries the first two stalls under the existing retry delay and reports the existing actionable repeated-incomplete-download error after the third. The watchdog stops as soon as the source body copy finishes, so checksum lookup and probing do not count as source-download inactivity. There is no total transfer deadline; continuously progressing large files remain eligible to finish.
