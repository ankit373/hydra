# Rebuild from the repo root with hyctl on PATH: vhs docs/demo/social.tape
# It writes docs/social-preview.png, the card link previews show.

Set Shell bash
Set FontSize 20
Set Width 1280
Set Height 640
Set Padding 40
Set Theme "Dracula"

Hide
Type "export PS1='$ ' HYDRA_HOME=$(mktemp -d) HOME=$(mktemp -d) && cd docs/demo && clear && printf 'hydra picks a model for each task, and can check the answer.\n\n'"
Enter
Type "cat report.txt"
Enter
Type "cat summary-bad.txt"
Enter
Type "hyctl oracle ground --by-sentence --prompt prompt.txt --candidate summary-bad.txt"
Enter
Sleep 2s
Show
Sleep 500ms
Screenshot docs/social-preview.png
