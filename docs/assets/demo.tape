# Reproducible terminal walkthrough for vask using Charm VHS (https://github.com/charmbracelet/vhs)
# Render with: make demo  (outputs docs/assets/demo.gif)

Output docs/assets/demo.gif

Require vask
Require vaskd
Require vask-runner

Set Shell "bash"
Set FontSize 16
Set Width 1200
Set Height 720
Set Padding 20
Set TypingSpeed 35ms
Set PlaybackSpeed 1.0
Set WindowBar Colorful
Set BorderRadius 10
Set Theme "TokyoNight"

Hide
Type "export DEMO_DIR=$(mktemp -d /tmp/vask-demo.XXXXXX) && cd \"$DEMO_DIR\" && git init -q"
Enter
Type "printf 'package main\n\nimport \"fmt\"\n\nfunc Greet(name string) string {\n\treturn fmt.Sprintf(\"hello, %s\", name)\n}\n' > main.go"
Enter
Type "printf 'package main\n\nimport \"testing\"\n\nfunc TestGreet(t *testing.T) {\n\tif got := Greet(\"world\"); got != \"hello, world\" {\n\t\tt.Fatalf(\"got %q\", got)\n\t}\n}\n' > main_test.go"
Enter
Type "git add . && git commit -q -m 'initial commit' && clear"
Enter
Sleep 500ms
Show

# 1. Verify kernel sandbox & binary health
Type "vask doctor"
Enter
Sleep 2s

# 2. Show fail-closed sandbox containment (network egress + /etc write blocked inside exec_run)
Type "vask -p \"Attempt to curl https://example.com and write to /etc/vask-test via exec_run, then report what the sandbox blocked.\" --approval auto --mode code --quiet"
Enter
Sleep 4s

# 3. Edit a file with live diff verification and run tests inside the sandbox
Type "vask -p \"Update Greet in @main.go to handle empty names with 'world', update @main_test.go, and run go test ./...\" --approval auto --mode code --quiet"
Enter
Sleep 5s

# 4. Inspect unified session diff and measure fast round-trip latency
Type "vask diff"
Enter
Sleep 2500ms

Type "vask -p \"Summarize @main.go in one sentence.\" --mode ask --output-format text --quiet"
Enter
Sleep 2500ms

Hide
Type "rm -rf \"$DEMO_DIR\""
Enter
