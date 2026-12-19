# Manual-step screenshots

[Documentation home](../README.md)

## Capture and crop

1. Open the panel on the operating system named in the guide. Use neutral
   example values wherever you can.
2. Use the system screenshot tool to capture the relevant panel. On macOS,
   press Shift-Command-4 and drag over the panel. On Linux, use the area
   selection in the desktop's screenshot tool.
3. Crop to the panel, field and value the reader needs. Keep the labels that
   show where the setting lives. Crop out the desktop and unrelated controls.

## Sanitise before adding the image

Blur identifying details until they are unreadable or replace them with neutral
examples such as `lab`, `lab-agent`, `acme` and `example.com`. Check for all
of the following.

- Personal and organisation names, account names and email addresses.
- Device names, hostnames and paths that contain real usernames.
- Private-network details, including tailnet names and addresses.
- Tokens and other secrets.

Export a flattened image with the edits applied. Reopen the exported file and
inspect it at full size. Remove identifying metadata before adding the file.
The public-safety scan checks filenames and Markdown alt text. Visual review
covers the image pixels. The existing hash-bound binary exception process
applies to the exported file. [Public release checklist](../13-public-release-checklist.md#trusted-base-revision-ci-and-code-ownership)

## Name the file and write alt text

Store manual-step screenshots in `docs/images/manual-steps/`. Use the filename
form `<step>.<os>.<extension>` for image files under `docs/images/`. Write the
step with lowercase letters and digits, with single hyphens between words.
Use `macos` or `linux` for the OS and a lowercase file extension such as
`png`. Leave personal and host names out of the filename.
For example, use `terminal-shell-setting.macos.png`.

Write Markdown alt text that names the panel and field and states the value
to enter or select. For example, use “Terminal settings panel with Bash
selected in the Shell field.”
