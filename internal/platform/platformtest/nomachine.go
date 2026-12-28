package platformtest

const noMachineUnit = "nxserver.service"

// NoMachineServer is the text of server.cfg on the made-up machine. Nobody compared it
// with a real one: it has the names from the guide of the maker, and one line with an
// address that nothing may print.
const NoMachineServer = `# Specify the TCP port where the NoMachine service is listening.
#NXTCPPort 4000
EnableUPnP NXTCP,NXUDP
#EnableLocalNetworkBroadcast 1
ProxyServer 192.0.2.50
EnableUPnP NXTCP
`

// NoMachineNode is the text of node.cfg on the made-up machine.
const NoMachineNode = "#EnableScreenBlanking 0\n"

// AddNoMachine puts a stand-in for a NoMachine server on the machine. It takes no
// connections: the tests see only its files, its package and its service.
func (m *UFW) AddNoMachine(running bool) error {
	for path, text := range map[string]string{
		"/etc/NX/nxserver": fakeProgram, "/usr/NX/etc/server.cfg": NoMachineServer, "/usr/NX/etc/node.cfg": NoMachineNode,
	} {
		if err := m.write(path, text); err != nil {
			return err
		}
	}
	m.SetUnit(noMachineUnit, FakeUnit{File: fakeEnabled, Active: running})
	m.mu.Lock()
	defer m.mu.Unlock()
	m.packages = "ii  nomachine-example 10.0.0-1\nrc  nomachine-old 9.0.0-1\n"
	return nil
}
