# Changelog

## 0.3.0 (not tagged yet)

- `tissue_mast_rotation` takes `handoff_weekday`, the handoff day by name (`monday` to `sunday`). It's the same setting as `handoff_day`, which stays: use one or the other. Both are read back from the server, so moving a config from one to the other plans no change when the day is the same. The `tissue_mast_rotation` data source has it too.
- Policy steps keep `call` and `mode` (round robin) on apply (#18). A policy whose steps had a call or round robin turned on in the app keeps them when Terraform updates it, unless the config sets them.
