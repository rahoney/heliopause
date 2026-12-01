# Ubuntu build metadata

This is the `main`/`amd64` index selection for the snapshot in `release-inputs.json`. The `InRelease` and `Packages.xz` files are original Ubuntu bytes from `https://snapshot.ubuntu.com/ubuntu/20261128T000000Z/`. Provisioning checks the fixed bytes and lets APT authenticate Ubuntu's signature, index digests and package plan. Package binaries are fetched separately and checked against that plan.

A future snapshot change must update the date and original metadata together. Verify each `InRelease` with the pinned builder's Ubuntu archive keyring and select `main/binary-amd64/Packages.xz` by its signed size and SHA-256 before updating `snapshot.sha256`. Verify the complete build outputs and Ubuntu package selection for the new snapshot.
