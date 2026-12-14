# Project images and alternate project configs

Let users choose a project image or switch launch profiles without editing global settings. `makeslop status` should check the same profile that `run` and `bg run` would use.

## Approaches

- A: Change only the launch commands. Smaller, but readiness could check the wrong image or report that none is configured.
- B (chosen): Share image and config selection across both launch commands and `status`. This requires adjusting check ordering internally but keeps readiness consistent with launch.

## Behavior

All three commands keep `-i/--image` and gain `-c/--config PATH`. For example, `makeslop status -c dev.yaml` and `makeslop bg run -c dev.yaml` select the same profile from the same directory.

- Use the first nonblank image: CLI, selected project's optional top-level `image:` string, global settings. Use existing image validation rules. Invalid project configuration remains an error even with a CLI image. No implicit default, pull or settings writes.
- Without `-c`, keep optional `.makeslop.yaml` at the registered project root. With `-c`, replace rather than merge that file. Resolve relative paths from the invocation directory; allow absolute and external paths. Reject empty, missing, symlink, nonregular or invalid explicit files and identify the selected path in errors. Never silently fall back.
- Only the source file changes. Resolve YAML paths and scan secrets against the original workspace root. Joined projects keep their own default files and never choose the image.
- Preserve read-only protection for the default file. Protect an alternate file inside the workspace against container writes and conflicting cache mounts, without exposing masked secrets. Do not mount an external file just because it was selected.
- `status` uses the selected file for image, scan and network checks, preserving check order and JSON shape. Invalid configs prevent readiness. Leave `init`, workspace registration and global settings format unchanged.

## Implementation and verification

Separate the selected file path from the workspace root in the project loader. Reuse the parsed config for each command's checks and share image selection. Keep dry runs free of Docker calls. Update command help and reference examples. Test precedence, project-only images, path resolution from subdirectories, replacement vs merging, explicit file errors, joined projects, mount protection, dry runs and status parity. Internal helper names and test organization are left to implementation.
