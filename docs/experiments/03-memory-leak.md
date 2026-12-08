# Experiment 02: Memory leak in worker

Predicton
1. What shape will the worker memory graph have over 15 minutes?
    - memory usage will rise to the limit then restart at the bottom repeatly, because of sigkill when memory reach the limit
2. When a pod hits 64Mi, what will kubectl get pods show? Same pod name or a new one? Which reason and exit code in kubectl describe pod?
    - Same name because k8s fire a sigkill (code 137) that restart the pod
3. Will users see errors? Which status codes, and how many? Both pods leak at about the same rate: what does that mean?
    - User could get 502 and 504 due to the worker got sigkill or still being create, both worker at the same time.
4. What will the killed worker's last log lines be? Will you see "shutting down"?
    - There will be no shutting down because sigkill does not let worker shutdown gracefully
5. Will the traces and metrics show the moment of the crash clearly?
    - Probably some hint, with request rate, error ratio, memory usage reach limit and restart, and maybe some latency.
6. Would more replicas (KEDA scaling up) fix this, delay it, or make it worse?
    - No, more replicas would not fix this. the fault is in the code itself, scaling more would probably make it worse.

