package main

import (
	"context"
	"fmt"
	"os"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
)

type model struct {
	app                *App
	targets            []*cleanupTarget
	cursor             int
	selected           map[int]struct{}
	scanning           bool
	spinner            spinner.Model
	confirmedSelection []*cleanupTarget // New field to store selected items
}

type scanFinishedMsg struct{}
type targetScannedMsg struct {
	index int
	size  int64
}

func initialModel(app *App, targets []*cleanupTarget) model {
	s := spinner.New()
	s.Spinner = spinner.Dot
	return model{
		app:      app,
		targets:  targets,
		selected: make(map[int]struct{}),
		scanning: true,
		spinner:  s,
	}
}

func (m model) Init() tea.Cmd {
	return m.spinner.Tick
}

func scanSizes(p *tea.Program, targets []*cleanupTarget) {
	ctx := context.Background()
	for i, t := range targets {
		if !exists(t.Path) {
			continue
		}
		size, err := dirSize(ctx, t.Path)
		if err == nil {
			p.Send(targetScannedMsg{index: i, size: size})
		}
	}
	p.Send(scanFinishedMsg{})
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch msg.String() {
		case "ctrl+c", "q":
			return m, tea.Quit
		case "up", "k":
			if m.cursor > 0 {
				m.cursor--
			}
		case "down", "j":
			if m.cursor < len(m.targets)-1 {
				m.cursor++
			}
		case "enter", " ":
			_, ok := m.selected[m.cursor]
			if ok {
				delete(m.selected, m.cursor)
			} else {
				m.selected[m.cursor] = struct{}{}
			}
		case "s": // Confirm selection and quit
			for i := range m.selected {
				m.confirmedSelection = append(m.confirmedSelection, m.targets[i])
			}
			return m, tea.Quit
		}
	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	case targetScannedMsg:
		m.targets[msg.index].Size = msg.size
		return m, nil
	case scanFinishedMsg:
		m.scanning = false
		return m, nil
	}
	return m, nil
}

func (m model) View() string {
	if m.scanning {
		return fmt.Sprintf("%s Scanning sizes...", m.spinner.View())
	}

	s := "Select items to clean:\n\n"
	for i, target := range m.targets {
		cursor := " "
		if m.cursor == i {
			cursor = ">"
		}
		checked := " "
		if _, ok := m.selected[i]; ok {
			checked = "x"
		}
		s += fmt.Sprintf("%s [%s] %s (%s)\n", cursor, checked, target.Description, formatBytes(target.Size))
	}
	s += "\nPress Enter/Space to select, s to confirm, q to quit.\n"
	return s
}

func runTUI(app *App) []*cleanupTarget {
	// The TUI takes over stdout, so we need to redirect the app's logger
	// to a file if we want to see logs. The existing setup already does this.
	targets, err := app.getCleanupTargets()
	if err != nil {
		fmt.Printf("Error getting cleanup targets: %v", err)
		os.Exit(1)
	}
	m := initialModel(app, targets)
	p := tea.NewProgram(m)

	go scanSizes(p, m.targets) // scan sizes in the background

	finalModel, err := p.Run()
	if err != nil {
		fmt.Printf("Error running TUI: %v", err)
		os.Exit(1)
	}

	if final, ok := finalModel.(model); ok {
		return final.confirmedSelection
	}
	return nil
}
