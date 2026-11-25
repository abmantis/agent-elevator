# Firejail snippet for sandboxes whose agents may use Agent Elevator.
# Include it from the agent's profile: include /path/to/agent-elevator.inc

# Let the sandbox reach the daemon socket. The directory is read-only so the
# agent can connect but can't replace the socket.
# Note: whitelisting anything in ${RUNUSER} hides everything else there
# (wayland, pulse/pipewire, gpg-agent, ssh-agent sockets, ...). If the
# agent needs one of those, whitelist it too.
noblacklist ${RUNUSER}/agent-elevator
whitelist ${RUNUSER}/agent-elevator
read-only ${RUNUSER}/agent-elevator

# AF_UNIX must be allowed. If the profile already has a `protocol` line, add
# `unix` to it instead of using this one.
protocol unix,inet,inet6

# Keep the approval code out of the agent's reach.
# No access to the display: the agent could screenshot the daemon's terminal.
x11 none
blacklist ${RUNUSER}/wayland-*
# No session bus: the agent could read notification history.
dbus-user none
# Private /tmp: hides tmux/screen sockets (tmux capture-pane).
private-tmp
