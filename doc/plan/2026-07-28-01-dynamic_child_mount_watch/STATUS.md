# Status — dynamic child mount detection

**State:** planned — all open questions resolved (DECISION.md D1–D6);
implementation not started.

## Checklist (mirrors PLAN.md implementation steps)

- [ ] 1. Resolver rework: per-resolve mount fd (D6)
- [ ] 2. Config knob `follow_child_mounts` default true (D3)
- [ ] 3. `fsRegistry` extraction (no behavior change)
- [ ] 4. Startup child adoption (replaces step-3c warning for followed roots)
- [ ] 5. Mount monitor (`mountwatch_linux.go`, epoll on mountinfo + debounce)
- [ ] 6. Gap kinds `GapMountAdded`/`GapMountRemoved` + `GapMarker.Path` (D4)
- [ ] 7. Runtime add/remove wiring in Run
- [ ] 8. Status surface for child mounts
- [ ] 9. e2e mount/unmount scenarios (incl. plain-`umount`-succeeds check)
- [ ] 10. Docs

## Open questions

None.

## Next action

Start implementation step 1 (resolver rework) — independent of the rest and
unblocks the D6 acceptance criterion.
