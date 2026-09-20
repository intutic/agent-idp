# harness-claudecode: second reference BYO harness (see main.py's doc) — Python instead of
# Go, proving the Agent-IDP AGENTIDP_* env contract and A2A protocol surface are genuinely
# runtime-agnostic. distroless/python3 has no shell/package manager, matching harness-echo's
# distroless/static minimalism as closely as a CPython runtime allows.
FROM gcr.io/distroless/python3-debian12:nonroot
WORKDIR /
COPY main.py main.py
USER nonroot:nonroot
EXPOSE 8080
# Found live (Aug 2026): stdout is fully block-buffered when not attached to a TTY (every
# container), so print()'s startup/request logs silently never reach `kubectl logs` without
# this — not even the process's own startup line. PYTHONUNBUFFERED is the standard fix
# (equivalent to `python3 -u`), set as an env var since ENTRYPOINT here is the exec form
# (no shell to expand a -u flag conditionally).
ENV PYTHONUNBUFFERED=1
ENTRYPOINT ["python3", "/main.py"]
