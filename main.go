package main

import (
	"bytes"
	"cmp"
	"context"
	"flag"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	modulev1 "buf.build/gen/go/bufbuild/registry/protocolbuffers/go/buf/registry/module/v1"
	"buf.build/go/protovalidate"
	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/list"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/tree"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/glamour/v2"
	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v3/formatters"
	"github.com/alecthomas/chroma/v3/lexers"
	"github.com/bufbuild/httplb"
	"github.com/charmbracelet/x/ansi"
	"github.com/cli/browser"
	"github.com/jdx/go-netrc"
	"google.golang.org/protobuf/reflect/protoregistry"
)

const (
	defaultRemote = "buf.build"

	// chromaFormatter is the chroma formatter name used for syntax highlighting.
	// This corresponds to [formatters.TTY256].
	chromaFormatter = "terminal256"
)

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Printf("error: %v\n", err)
		os.Exit(1)
	}
}

type runFlags struct {
	remote    string
	token     string
	reference string
}

func parseRunFlags(args []string) (runFlags, error) {
	var flags runFlags
	fs := flag.NewFlagSet("buftui", flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: %s [flags]\n", fs.Name())
		fs.PrintDefaults()
	}

	fs.StringVar(&flags.remote, "remote", "", "BSR remote")
	fs.StringVar(&flags.token, "token", "", "Set token for authentication (default: password for remote in ~/.netrc)")
	fs.StringVar(&flags.token, "t", "", "Set token for authentication (default: password for remote in ~/.netrc)")
	// `-r` is for reference, which should generally be preferred.
	fs.StringVar(&flags.reference, "reference", "", "Set BSR reference to open")
	fs.StringVar(&flags.reference, "r", "", "Set BSR reference to open")

	if err := fs.Parse(args); err != nil {
		// flag.Parse already invokes Usage for its built-in -h/--help handling.
		if err != flag.ErrHelp {
			fs.Usage()
		}
		return runFlags{}, err
	}
	return flags, nil
}

func run(_ context.Context, args []string) error {
	flags, err := parseRunFlags(args)
	if err != nil {
		return err
	}

	parsedRemote, parsedReference, err := parseReference(flags.reference)
	if err != nil {
		return fmt.Errorf("parsing reference flag: %w", err)
	}
	if parsedRemote != "" && flags.remote != "" && flags.remote != parsedRemote {
		return fmt.Errorf("cannot provide conflicting `--remote` flag (%s) and reference remote (%s)", flags.remote, parsedRemote)
	}
	// We know the remotes at least aren't conflicting, so take whichever is non-empty.
	remote := cmp.Or(parsedRemote, flags.remote, defaultRemote)
	// Sanity check for `--remote ""`, or an invalid parsed reference.
	if remote == "" {
		return fmt.Errorf("remote cannot be empty")
	}

	token := flags.token
	if token == "" {
		var err error
		token, err = getTokenFromNetrc(remote)
		if err != nil {
			return fmt.Errorf("getting netrc credentials for remote %q: %w", remote, err)
		}
	}

	executable, err := os.Executable()
	if err != nil {
		executable = "buftui"
	}

	httpClient := httplb.NewClient()
	defer httpClient.Close()

	initialState := modelStateNavigating
	if parsedReference != nil {
		initialState = modelStateLoadingReference
	}

	delegate := list.NewDefaultDelegate()

	moduleList := list.New(nil, delegate, 20, 20)
	moduleList.SetShowHelp(false)
	moduleList.SetStatusBarItemName("module", "modules")

	commitList := list.New(nil, delegate, 20, 20)
	commitList.SetShowHelp(false)
	commitList.SetStatusBarItemName("commit", "commits")

	commitFilesList := list.New(nil, delegate, 20, 20)
	commitFilesList.SetShowHelp(false)
	commitFilesList.SetShowTitle(false)
	commitFilesList.SetStatusBarItemName("file", "files")

	labelsList := list.New(nil, delegate, 20, 20)
	labelsList.SetShowHelp(false)
	labelsList.SetShowTitle(false)
	labelsList.SetStatusBarItemName("label", "labels")

	docsList := list.New(nil, delegate, 20, 20)
	docsList.SetShowHelp(false)
	docsList.SetShowTitle(false)
	docsList.SetStatusBarItemName("definition", "definitions")

	// Docs entries can have long lines (e.g. several custom options stacked
	// on one field or method) -- wrap them instead of silently clipping.
	docsViewport := viewport.New()
	docsViewport.SoftWrap = true

	// The deps tab renders a navigable tree; the app draws its own help bar.
	depsTree := tree.New(nil, 0, 0)
	depsTree.SetShowHelp(false)

	model := model{
		state:            initialState,
		spinner:          spinner.New(spinner.WithSpinner(spinner.Dot)),
		client:           newClient(httpClient, remote, token),
		help:             help.New(),
		keys:             keys,
		currentReference: parsedReference,
		navigateInput:    newNavigateInput(),
		docsSearchInput:  newDocsSearchInput(),
		docsMatchIdx:     -1,
		remote:           remote,
		executable:       executable,
		fileViewport:     viewport.New(),

		moduleList:      moduleList,
		commitList:      commitList,
		commitFilesList: commitFilesList,
		labelsList:      labelsList,
		docsList:        docsList,
		docsViewport:    docsViewport,
		depsTree:        depsTree,
	}

	// Style for a dark background up front -- the same assumption list.New
	// makes -- so the app is styled before (or without) a background color
	// response.
	model.applyStyles(defaultIsDark)

	if _, err := tea.NewProgram(model).Run(); err != nil {
		return err
	}
	return nil
}

type modelState int

const (
	modelStateBrowsingModules modelState = iota
	modelStateBrowsingCommits
	modelStateBrowsingCommitContents
	modelStateBrowsingCommitFileContents
	modelStateNavigating
	modelStateLoadingReference
	modelStateLoadingModules
	modelStateLoadingCommits
	modelStateLoadingCommitFileContents
)

type model struct {
	// (Basically) Static
	listStyles     list.Styles
	listItemStyles list.DefaultItemStyles
	spinner        spinner.Model
	client         *client
	keys           keyMap
	remote         string
	// executable is the command that starts buftui, for [tea.ProgramResume].
	executable string
	// quitting is set when the user quits, so the terminal does not resume buftui.
	quitting bool

	// State - where are we?
	state         modelState
	previousState modelState
	// Should exit when setting this.
	err error
	// navigateErr holds a recoverable error to display in the navigate view.
	navigateErr error

	// State-related data
	currentOwner            string
	currentModule           string
	currentDefaultLabelName string
	currentCommitID         string
	currentModules          modulesMsg
	currentCommits          []*modulev1.Commit
	nextCommitsPageToken    string
	loadingMoreCommits      bool
	currentCommitFiles      []*modulev1.File
	currentReference        *modulev1.ResourceRef_Name
	currentLabels           []*modulev1.Label
	loadingLabels           bool
	compiledDocs            *protoregistry.Files
	loadingDocs             bool
	// docsErr holds the error from the most recent failed compileDocs
	// attempt, so the docs tab can show it instead of falling back to the
	// misleading "No proto files found" (as if the module were genuinely
	// empty). Cleared on a new compile attempt or a successful one.
	docsErr error
	// docsCancel cancels the in-flight compileDocs call, if any, so backing
	// out of a commit whose docs are still compiling actually frees up the
	// network connection and local compilation instead of leaving them
	// running in the background for the rest of compileDocsTimeout.
	docsCancel        context.CancelFunc
	ownProtoFilePaths map[string]bool
	// docsSearchActive is true while the docs-content search input is
	// visible and capturing keys. docsMatches/docsMatchIdx persist after
	// search closes, so "n"/"N" keep navigating matches independent of
	// this flag.
	docsSearchActive bool
	docsSearchInput  textinput.Model
	// docsMatches holds the current search's match byte-offset ranges (see
	// docsSearchMatches), and docsMatchIdx the currently-jumped-to one
	// (-1 if none). Scrolling is computed and applied directly (docsMatchLine
	// + docsViewport.SetYOffset) rather than via
	// viewport.Model.SetHighlights/EnsureVisible, which was found via live
	// testing to compute the wrong line for realistically complex content.
	docsMatches  [][]int
	docsMatchIdx int

	// depsLoaded reports whether depsTree holds the dependency graph for the
	// current commit (see deps.go). It's fetched lazily on first entering the
	// Deps tab rather than eagerly alongside docs -- it costs 3 RPCs (graph +
	// batched module/owner name resolution) that most commit views never
	// look at.
	depsLoaded  bool
	loadingDeps bool
	depsErr     error
	// depsCount is how many distinct commits the current one depends on,
	// shown in the deps tab's status bar the way each list shows its item
	// count. depsStatus temporarily replaces it with the result of the last
	// yank/browse there; depsStatusSeq discards the expiry of a message that
	// a newer one has already replaced.
	depsCount     int
	depsStatus    string
	depsStatusSeq int

	// Tab state
	activeCommitTab commitTab

	// Sub-models
	moduleList      list.Model
	commitList      list.Model
	commitFilesList list.Model
	labelsList      list.Model
	docsList        list.Model
	docsViewport    viewport.Model
	depsTree        tree.Model
	fileViewport    viewport.Model
	navigateInput   textinput.Model
	help            help.Model

	// Navigate input suggestions state
	currentSuggestionsKey string

	isDark bool
}

func (m model) Init() tea.Cmd {
	inits := []tea.Cmd{
		m.spinner.Tick,
		tea.RequestBackgroundColor,
	}
	if m.currentReference != nil {
		inits = append(inits, m.client.getResource(m.currentReference))
	}
	return tea.Batch(inits...)
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.BackgroundColorMsg:
		m.applyStyles(msg.IsDark())

	case tea.WindowSizeMsg:
		m.resize(msg.Width, msg.Height)

	case resourceMsg:
		switch retrievedResource := msg.retrievedResource.Value.(type) {
		case *modulev1.Resource_Module:
			m.currentOwner = msg.requestedResource.Owner
			m.currentModule = retrievedResource.Module.Name
			m.state = modelStateLoadingCommits
			return m, m.client.listCommits(m.currentOwner, m.currentModule)
		case *modulev1.Resource_Commit:
			m.currentOwner = msg.requestedResource.Owner
			m.currentModule = msg.requestedResource.Module
			m.currentCommitID = retrievedResource.Commit.Id
			m.state = modelStateLoadingCommitFileContents
			return m, m.client.getCommitContent(m.currentCommitID)
		case *modulev1.Resource_Label:
			m.currentOwner = msg.requestedResource.Owner
			m.currentModule = msg.requestedResource.Module
			m.currentCommitID = retrievedResource.Label.CommitId
			m.state = modelStateLoadingCommitFileContents
			return m, m.client.getCommitContent(m.currentCommitID)
		default:
			m.state = modelStateNavigating
			m.navigateErr = fmt.Errorf("cannot handle resource of type %T", retrievedResource)
			return m, nil
		}

	case modulesMsg:
		m.state = modelStateBrowsingModules
		m.currentModules = msg
		if len(m.currentModules) == 0 {
			return m, nil
		}
		modules := make([]list.Item, len(m.currentModules))
		for i, currentModule := range m.currentModules {
			modules[i] = &module{underlying: currentModule, remote: m.remote, owner: m.currentOwner}
		}
		m.moduleList.SetItems(modules)
		ownerURL := "https://" + m.remote + "/" + m.currentOwner
		m.moduleList.Title = breadcrumb(
			m.remote, "https://"+m.remote,
			m.currentOwner, ownerURL,
		)
		m.moduleList.InfiniteScrolling = false
		m.moduleList.AdditionalFullHelpKeys = func() []key.Binding {
			return []key.Binding{keys.Right}
		}
		m.moduleList.AdditionalShortHelpKeys = func() []key.Binding {
			return []key.Binding{keys.Right}
		}
		return m, nil

	case commitsMsg:
		m.state = modelStateBrowsingCommits
		m.currentCommits = msg.commits
		m.nextCommitsPageToken = msg.nextPageToken
		m.loadingMoreCommits = false
		// Reset label state when entering a new module.
		m.currentLabels = nil
		m.loadingLabels = false
		m.labelsList.SetItems(nil)
		if len(m.currentCommits) == 0 {
			return m, nil
		}
		commits := make([]list.Item, len(m.currentCommits))
		for i, currentCommit := range m.currentCommits {
			commits[i] = &commit{underlying: currentCommit, remote: m.remote, owner: m.currentOwner, moduleName: m.currentModule}
		}
		m.commitList.SetItems(commits)
		moduleURL := "https://" + m.remote + "/" + m.currentOwner + "/" + m.currentModule
		m.commitList.Title = breadcrumb(
			m.remote, "https://"+m.remote,
			m.currentOwner, "https://"+m.remote+"/"+m.currentOwner,
			m.currentModule, moduleURL,
		)
		m.commitList.InfiniteScrolling = false
		m.commitList.AdditionalFullHelpKeys = func() []key.Binding {
			return []key.Binding{keys.Left, keys.Right}
		}
		m.commitList.AdditionalShortHelpKeys = func() []key.Binding {
			return []key.Binding{keys.Left, keys.Right}
		}
		return m, nil

	case moreCommitsMsg:
		m.nextCommitsPageToken = msg.nextPageToken
		m.loadingMoreCommits = false
		m.currentCommits = append(m.currentCommits, msg.commits...)
		existingItems := m.commitList.Items()
		newItems := make([]list.Item, len(msg.commits))
		for i, c := range msg.commits {
			newItems[i] = &commit{underlying: c, remote: m.remote, owner: m.currentOwner, moduleName: m.currentModule}
		}
		return m, m.commitList.SetItems(slices.Concat(existingItems, newItems))

	case contentsMsg:
		m.state = modelStateBrowsingCommitContents
		m.activeCommitTab = commitTabDocs
		m.currentCommitFiles = msg.Files
		// Track which paths belong to this module for docs entity filtering.
		m.ownProtoFilePaths = make(map[string]bool)
		for _, f := range msg.Files {
			if strings.HasSuffix(f.Path, ".proto") {
				m.ownProtoFilePaths[f.Path] = true
			}
		}
		// Reset docs state for the new commit. Cancel any still-running
		// compile for a previously-selected commit first -- shouldn't
		// normally happen (the only path to selecting a different commit
		// goes through the Back handler below, which already cancels), but
		// cheap insurance against a stale compile clobbering this one's
		// result if some other path ever reaches here.
		if m.docsCancel != nil {
			m.docsCancel()
		}
		m.compiledDocs = nil
		m.loadingDocs = true
		m.docsErr = nil
		m.docsList.SetItems(nil)
		// Reset deps state too -- it's specific to the commit just left.
		m.depsLoaded = false
		m.loadingDeps = false
		m.depsErr = nil
		m.depsCount = 0
		m.depsStatus = ""
		m.depsTree.SetNodes(tree.NewNode())
		commitFiles := make([]list.Item, len(m.currentCommitFiles))
		for i, currentCommitFile := range m.currentCommitFiles {
			commitFiles[i] = &commitFile{underlying: currentCommitFile, remote: m.remote, owner: m.currentOwner, moduleName: m.currentModule, commitID: m.currentCommitID}
		}
		m.commitFilesList.SetItems(commitFiles)
		m.commitFilesList.InfiniteScrolling = false
		m.commitFilesList.AdditionalFullHelpKeys = func() []key.Binding {
			return []key.Binding{keys.Left, keys.Right}
		}
		m.commitFilesList.AdditionalShortHelpKeys = func() []key.Binding {
			return []key.Binding{keys.Left, keys.Right}
		}
		commitFileItem := m.commitFilesList.SelectedItem()
		commitFile, ok := commitFileItem.(*commitFile)
		if !ok {
			m.err = fmt.Errorf("invalid list item type: expected commitFile")
			return m, tea.Quit
		}
		m.updateFileView(commitFile.underlying)
		ctx, cancel := context.WithTimeout(context.Background(), compileDocsTimeout)
		m.docsCancel = cancel
		return m, m.client.compileDocs(ctx, m.currentCommitID, m.currentCommitFiles)

	case docsMsg:
		m.compiledDocs = msg.files
		m.loadingDocs = false
		m.docsErr = nil
		if m.docsCancel != nil {
			m.docsCancel()
			m.docsCancel = nil
		}
		items := packagesFromDocs(m.compiledDocs, m.ownProtoFilePaths)
		m.docsList.SetItems(items)
		m.resetDocsSearch()
		if len(items) > 0 {
			if pkg, ok := m.docsList.SelectedItem().(*docsPackage); ok {
				m.docsViewport.SetContent(renderPackage(pkg, m.isDark))
			}
		}
		if len(msg.skipped) > 0 {
			// Let the user know something was intentionally omitted, rather
			// than leaving them to wonder why a message they expected isn't
			// documented -- currently only legacy MessageSet messages (see
			// stripMessageSets) are ever skipped this way.
			noun := "message"
			if len(msg.skipped) != 1 {
				noun = "messages"
			}
			note := fmt.Sprintf("Skipped %d legacy MessageSet %s (unsupported): %s", len(msg.skipped), noun, strings.Join(msg.skipped, ", "))
			return m, m.docsList.NewStatusMessage(note)
		}
		return m, nil

	case depsMsg:
		m.loadingDeps = false
		m.depsErr = nil
		m.depsLoaded = true
		m.depsCount = msg.count
		m.depsTree.SetNodes(msg.root)
		return m, nil

	case depsErrMsg:
		m.loadingDeps = false
		m.depsErr = msg.err
		return m, nil

	case depsStatusExpiredMsg:
		if msg.seq == m.depsStatusSeq {
			m.depsStatus = ""
		}
		return m, nil

	case docsErrMsg:
		// A dedicated message type, not the generic errMsg: loadingDocs
		// stays true for up to compileDocsTimeout, during which an
		// unrelated concurrent command (e.g. a labels fetch, triggered by
		// switching tabs mid-compile) can also fail. Inferring "this error
		// is from compileDocs" from "loadingDocs happens to still be true"
		// would misattribute that unrelated error, and would wrongly
		// cancel a compile that was actually still going to succeed.
		m.loadingDocs = false
		m.docsErr = msg.err
		if m.docsCancel != nil {
			m.docsCancel()
			m.docsCancel = nil
		}
		return m, nil

	case labelsMsg:
		m.loadingLabels = false
		m.currentLabels = []*modulev1.Label(msg)

		// Default label first, then others sorted by UpdateTime descending.
		var defaultLabel *modulev1.Label
		var otherLabels []*modulev1.Label
		for _, label := range m.currentLabels {
			if label.Name == m.currentDefaultLabelName {
				defaultLabel = label
			} else {
				otherLabels = append(otherLabels, label)
			}
		}
		slices.SortStableFunc(otherLabels, func(a, b *modulev1.Label) int {
			return b.UpdateTime.AsTime().Compare(a.UpdateTime.AsTime())
		})
		labels := make([]list.Item, 0, len(m.currentLabels))
		if defaultLabel != nil {
			labels = append(labels, &labelItem{underlying: defaultLabel, remote: m.remote, owner: m.currentOwner, moduleName: m.currentModule, isDefault: true})
		}
		for _, label := range otherLabels {
			labels = append(labels, &labelItem{underlying: label, remote: m.remote, owner: m.currentOwner, moduleName: m.currentModule})
		}
		m.labelsList.SetItems(labels)
		return m, nil

	case navigateSuggestionsMsg:
		m.navigateInput.SetSuggestions([]string(msg))
		return m, nil

	case errMsg:
		errStr := lipgloss.NewStyle().Foreground(colorError).Render(msg.err.Error())
		switch m.state {
		case modelStateLoadingModules, modelStateBrowsingModules:
			m.state = modelStateBrowsingModules
			return m, m.moduleList.NewStatusMessage(errStr)
		case modelStateLoadingCommits, modelStateBrowsingCommits:
			m.state = modelStateBrowsingCommits
			return m, m.commitList.NewStatusMessage(errStr)
		case modelStateLoadingCommitFileContents,
			modelStateBrowsingCommitContents,
			modelStateBrowsingCommitFileContents:
			m.loadingLabels = false
			m.state = modelStateBrowsingCommitContents
			if m.activeCommitTab == commitTabLabels {
				return m, m.labelsList.NewStatusMessage(errStr)
			}
			return m, m.commitFilesList.NewStatusMessage(errStr)
		case modelStateLoadingReference, modelStateNavigating:
			m.state = modelStateNavigating
			m.navigateErr = msg.err
			return m, nil
		default:
			// Fallback for any state not explicitly handled above — show the
			// error in the navigate view rather than halting.
			m.state = modelStateNavigating
			m.navigateErr = msg.err
			return m, nil
		}

	case tea.KeyPressMsg:
		if key.Matches(msg, m.keys.Quit) {
			m.quitting = true
			return m, tea.Quit
		}
		// While the docs search input is active, it owns all keys except
		// esc (cancel) and enter (run the search and close the input;
		// matches persist afterward for n/N to navigate).
		if m.docsSearchActive {
			switch {
			case key.Matches(msg, m.keys.Back):
				m.docsSearchActive = false
				m.resetDocsSearch()
				return m, nil
			case key.Matches(msg, m.keys.Enter):
				m.docsSearchActive = false
				m.docsMatches = docsSearchMatches(m.docsViewport.GetContent(), m.docsSearchInput.Value())
				m.docsMatchIdx = -1
				if len(m.docsMatches) > 0 {
					m.docsMatchIdx = 0
					m.jumpToDocsMatch()
				}
				return m, nil
			}
			var cmd tea.Cmd
			m.docsSearchInput, cmd = m.docsSearchInput.Update(msg)
			return m, cmd
		}
		// When a list is actively filtering, pass all keys through to it
		// rather than handling our own keybindings.
		if m.activeListIsFiltering() {
			break
		}
		switch {
		case key.Matches(msg, m.keys.Help):
			m.help.ShowAll = !m.help.ShowAll

		case key.Matches(msg, m.keys.Search):
			if m.state == modelStateBrowsingCommitFileContents && m.activeCommitTab == commitTabDocs {
				m.docsSearchActive = true
				m.docsSearchInput.Reset()
				m.docsSearchInput.Focus()
				return m, nil
			}

		case key.Matches(msg, m.keys.SearchNext):
			if m.state == modelStateBrowsingCommitFileContents && m.activeCommitTab == commitTabDocs && len(m.docsMatches) > 0 {
				m.docsMatchIdx = (m.docsMatchIdx + 1) % len(m.docsMatches)
				m.jumpToDocsMatch()
				return m, nil
			}

		case key.Matches(msg, m.keys.SearchPrev):
			if m.state == modelStateBrowsingCommitFileContents && m.activeCommitTab == commitTabDocs && len(m.docsMatches) > 0 {
				m.docsMatchIdx = (m.docsMatchIdx - 1 + len(m.docsMatches)) % len(m.docsMatches)
				m.jumpToDocsMatch()
				return m, nil
			}

		case key.Matches(msg, m.keys.TabLeft):
			if m.state == modelStateBrowsingCommitContents || m.state == modelStateBrowsingCommitFileContents {
				if m.state == modelStateBrowsingCommitFileContents {
					m.state = modelStateBrowsingCommitContents
				}
				m.activeCommitTab = (m.activeCommitTab - 1 + commitTabCount) % commitTabCount
				return m, m.loadTabIfNeeded()
			}

		case key.Matches(msg, m.keys.TabRight):
			if m.state == modelStateBrowsingCommitContents || m.state == modelStateBrowsingCommitFileContents {
				if m.state == modelStateBrowsingCommitFileContents {
					m.state = modelStateBrowsingCommitContents
				}
				m.activeCommitTab = (m.activeCommitTab + 1) % commitTabCount
				return m, m.loadTabIfNeeded()
			}

		case key.Matches(msg, m.keys.Back):
			switch m.state {
			case modelStateNavigating:
				m.state = m.previousState
				return m, nil
			case modelStateBrowsingModules:
				if m.moduleList.FilterState() != list.Unfiltered {
					m.moduleList.ResetFilter()
					return m, nil
				}
				m.quitting = true
				return m, tea.Quit
			case modelStateBrowsingCommits:
				m.state = modelStateLoadingModules
				m.commitList.ResetSelected()
				return m, m.client.listModules(m.currentOwner)
			case modelStateBrowsingCommitContents:
				if m.docsCancel != nil {
					m.docsCancel()
					m.docsCancel = nil
				}
				m.state = modelStateLoadingCommits
				m.commitFilesList.ResetSelected()
				return m, m.client.listCommits(m.currentOwner, m.currentModule)
			case modelStateBrowsingCommitFileContents:
				m.state = modelStateBrowsingCommitContents
				return m, nil
			}

		case key.Matches(msg, m.keys.Navigate):
			// From anywhere other than the navigate state, "g"
			// enters a navigate state.
			if m.state != modelStateNavigating {
				m.previousState = m.state
				m.state = modelStateNavigating
				m.navigateInput.Reset()
				m.navigateInput.SetSuggestions(nil)
				m.currentSuggestionsKey = ""
				m.navigateErr = nil
				return m, nil
			}

		case key.Matches(msg, m.keys.Enter):
			switch m.state {
			case modelStateNavigating:
				if m.navigateInput.Err != nil {
					// Don't allow a submission if the input doesn't validate.
					return m, nil
				}
				navigateValue := m.navigateInput.Value()
				// Try to parse as a reference
				parsedRemote, parsedReference, err := parseReference(navigateValue)
				if err == nil && parsedReference != nil {
					// It's a reference, navigate directly to it
					if parsedRemote != "" && m.remote != parsedRemote && parsedRemote != defaultRemote {
						m.navigateErr = fmt.Errorf("cannot navigate to reference on different remote (%s) than current remote (%s)", parsedRemote, m.remote)
						return m, nil
					}
					m.currentReference = parsedReference
					m.state = modelStateLoadingReference
					return m, m.client.getResource(parsedReference)
				}
				// Otherwise, treat it as an owner
				m.currentOwner = navigateValue
				return m, m.client.listModules(m.currentOwner)
			}
			// enter or l are equivalent for all the cases below.
			fallthrough

		case key.Matches(msg, m.keys.Right):
			switch m.state {
			case modelStateBrowsingModules:
				if len(m.currentModules) == 0 {
					return m, nil
				}
				m.state = modelStateLoadingCommits
				item := m.moduleList.SelectedItem()
				module, ok := item.(*module)
				if !ok {
					m.err = fmt.Errorf("invalid list item type: expected module")
					return m, tea.Quit
				}
				m.currentModule = module.underlying.Name
				m.currentDefaultLabelName = module.underlying.DefaultLabelName
				return m, m.client.listCommits(m.currentOwner, m.currentModule)
			case modelStateBrowsingCommits:
				if len(m.currentCommits) == 0 {
					return m, nil
				}
				m.state = modelStateLoadingCommitFileContents
				item := m.commitList.SelectedItem()
				commit, ok := item.(*commit)
				if !ok {
					m.err = fmt.Errorf("invalid list item type: expected commit")
					return m, tea.Quit
				}
				m.currentCommitID = commit.underlying.Id
				return m, m.client.getCommitContent(m.currentCommitID)
			case modelStateBrowsingCommitContents:
				switch m.activeCommitTab {
				case commitTabDocs:
					m.state = modelStateBrowsingCommitFileContents
					return m, nil
				case commitTabFiles:
					m.state = modelStateBrowsingCommitFileContents
					return m, nil
				case commitTabLabels:
					if len(m.currentLabels) == 0 {
						return m, nil
					}
					item := m.labelsList.SelectedItem()
					label, ok := item.(*labelItem)
					if !ok {
						m.err = fmt.Errorf("invalid list item type: expected labelItem")
						return m, tea.Quit
					}
					m.currentCommitID = label.underlying.CommitId
					m.state = modelStateLoadingCommitFileContents
					return m, m.client.getCommitContent(m.currentCommitID)
				}
			}

		case key.Matches(msg, m.keys.Left):
			switch m.state {
			case modelStateBrowsingCommitFileContents:
				m.state = modelStateBrowsingCommitContents
				return m, nil
			case modelStateBrowsingCommitContents:
				if m.activeCommitTab == commitTabDeps {
					// In the deps tree, ←/h collapses the node under the
					// cursor; only once it's collapsed does it go back out
					// to the commit list.
					if node := selectedDepTreeNode(m.depsTree); node != nil && node.IsOpen() {
						m.depsTree.CloseCurrentNode()
						return m, nil
					}
				}
				if m.docsCancel != nil {
					m.docsCancel()
					m.docsCancel = nil
				}
				m.state = modelStateLoadingCommits
				m.commitFilesList.ResetSelected()
				return m, m.client.listCommits(m.currentOwner, m.currentModule)
			case modelStateBrowsingCommits:
				// TODO: Hook this up to caching.
				m.state = modelStateLoadingModules
				m.commitList.ResetSelected()
				return m, m.client.listModules(m.currentOwner)
			}

		case key.Matches(msg, m.keys.Yank):
			var text string
			var statusList *list.Model
			switch m.state {
			case modelStateBrowsingModules:
				module, ok := m.moduleList.SelectedItem().(*module)
				if !ok {
					m.err = fmt.Errorf("invalid list item type: expected module")
					return m, tea.Quit
				}
				text = m.buildBrowserURL("module", module.underlying.Name)
				statusList = &m.moduleList
			case modelStateBrowsingCommits:
				commit, ok := m.commitList.SelectedItem().(*commit)
				if !ok {
					m.err = fmt.Errorf("invalid list item type: expected commit")
					return m, tea.Quit
				}
				text = m.buildBrowserURL("tree", commit.underlying.Id)
				statusList = &m.commitList
			case modelStateBrowsingCommitContents, modelStateBrowsingCommitFileContents:
				if m.state == modelStateBrowsingCommitContents && m.activeCommitTab == commitTabDeps {
					dep, ok := selectedDepNode(m.depsTree)
					if !ok || dep.href == "" {
						return m, nil
					}
					url := strings.TrimPrefix(dep.href, "https://")
					return m, tea.Batch(tea.SetClipboard(url), m.setDepsStatus("copied "+url))
				}
				commitFile, ok := m.commitFilesList.SelectedItem().(*commitFile)
				if !ok {
					m.err = fmt.Errorf("invalid list item type: expected commitFile")
					return m, tea.Quit
				}
				if m.state == modelStateBrowsingCommitFileContents {
					// Copy file content when in the file viewer.
					text = string(commitFile.underlying.Content)
				} else {
					text = m.buildBrowserURL("file", commitFile.underlying.Path)
				}
				statusList = &m.commitFilesList
			}
			if text != "" && statusList != nil {
				text = strings.TrimPrefix(text, "https://")
				return m, tea.Batch(
					tea.SetClipboard(text),
					statusList.NewStatusMessage("copied!"),
				)
			}

		case key.Matches(msg, m.keys.Browse):
			var url string
			var list list.Model
			switch m.state {
			case modelStateBrowsingCommitFileContents:
				list = m.commitFilesList
				commitFile, ok := m.commitFilesList.SelectedItem().(*commitFile)
				if !ok {
					m.err = fmt.Errorf("invalid list item type: expected commitFile")
					return m, tea.Quit
				}
				url = m.buildBrowserURL("file", commitFile.underlying.Path)
			case modelStateBrowsingCommitContents:
				if m.activeCommitTab == commitTabDeps {
					dep, ok := selectedDepNode(m.depsTree)
					if !ok || dep.href == "" {
						return m, nil
					}
					if err := browser.OpenURL(dep.href); err != nil {
						errStr := lipgloss.NewStyle().Foreground(colorError).Render(fmt.Sprintf("opening URL %q: %s", dep.href, err))
						return m, m.setDepsStatus(errStr)
					}
					return m, m.setDepsStatus("opened " + renderHyperlink(dep.href, dep.href))
				}
				list = m.commitFilesList
				commitFile, ok := m.commitFilesList.SelectedItem().(*commitFile)
				if !ok {
					m.err = fmt.Errorf("invalid list item type: expected commitFile")
					return m, tea.Quit
				}
				url = m.buildBrowserURL("file", commitFile.underlying.Path)
			case modelStateBrowsingCommits:
				list = m.commitList
				commit, ok := m.commitList.SelectedItem().(*commit)
				if !ok {
					m.err = fmt.Errorf("invalid list item type: expected commit")
					return m, tea.Quit
				}
				url = m.buildBrowserURL("tree", commit.underlying.Id)
			case modelStateBrowsingModules:
				list = m.moduleList
				module, ok := m.moduleList.SelectedItem().(*module)
				if !ok {
					m.err = fmt.Errorf("invalid list item type: expected module")
					return m, tea.Quit
				}
				url = m.buildBrowserURL("module", module.underlying.Name)
			}
			if url != "" {
				if err := browser.OpenURL(url); err != nil {
					errStr := lipgloss.NewStyle().Foreground(colorError).Render(fmt.Sprintf("opening URL %q: %s", url, err))
					return m, list.NewStatusMessage(errStr)
				}
				return m, list.NewStatusMessage("opened " + lipgloss.NewStyle().Hyperlink(url).Render(url))
			}

		case key.Matches(msg, m.keys.BrowseSCM):
			if m.state == modelStateBrowsingCommits {
				commit, ok := m.commitList.SelectedItem().(*commit)
				if !ok {
					m.err = fmt.Errorf("invalid list item type: expected commit")
					return m, tea.Quit
				}
				if url := commit.underlying.SourceControlUrl; url != "" {
					if err := browser.OpenURL(url); err != nil {
						errStr := lipgloss.NewStyle().Foreground(colorError).Render(fmt.Sprintf("opening URL %q: %s", url, err))
						return m, m.commitList.NewStatusMessage(errStr)
					}
					return m, m.commitList.NewStatusMessage("opened " + lipgloss.NewStyle().Hyperlink(url).Render(url))
				}
			}
		}

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	}

	var cmd tea.Cmd
	switch m.state {
	case modelStateBrowsingModules:
		m.moduleList, cmd = m.moduleList.Update(msg)
	case modelStateBrowsingCommits:
		m.commitList, cmd = m.commitList.Update(msg)
		if !m.loadingMoreCommits &&
			m.nextCommitsPageToken != "" &&
			m.commitList.Paginator.OnLastPage() {
			m.loadingMoreCommits = true
			cmd = tea.Batch(cmd, m.client.listMoreCommits(m.currentOwner, m.currentModule, m.nextCommitsPageToken))
		}
	case modelStateBrowsingCommitContents:
		switch m.activeCommitTab {
		case commitTabFiles:
			m.commitFilesList, cmd = m.commitFilesList.Update(msg)
			item := m.commitFilesList.SelectedItem()
			commitFile, ok := item.(*commitFile)
			if !ok {
				m.err = fmt.Errorf("invalid list item type: expected commitFile")
				return m, tea.Quit
			}
			m.updateFileView(commitFile.underlying)
			m.fileViewport.GotoTop()
		case commitTabLabels:
			m.labelsList, cmd = m.labelsList.Update(msg)
		case commitTabDeps:
			m.depsTree, cmd = m.depsTree.Update(msg)
		case commitTabDocs:
			prevIdx := m.docsList.Index()
			m.docsList, cmd = m.docsList.Update(msg)
			if m.docsList.Index() != prevIdx {
				if pkg, ok := m.docsList.SelectedItem().(*docsPackage); ok {
					m.resetDocsSearch()
					m.docsViewport.SetContent(renderPackage(pkg, m.isDark))
					m.docsViewport.GotoTop()
				}
			}
		}
	case modelStateBrowsingCommitFileContents:
		if m.activeCommitTab == commitTabDocs {
			m.docsViewport, cmd = m.docsViewport.Update(msg)
		} else {
			m.fileViewport, cmd = m.fileViewport.Update(msg)
		}
	case modelStateNavigating:
		m.navigateInput, cmd = m.navigateInput.Update(msg)
		inputValue := m.navigateInput.Value()
		if strings.Contains(inputValue, ":") {
			if key := labelSuggestionsModule(inputValue); key != "" && key != m.currentSuggestionsKey {
				m.currentSuggestionsKey = key
				owner, module, _ := strings.Cut(key, "/")
				cmd = tea.Batch(cmd, m.client.fetchLabelSuggestions(owner, module))
			}
		} else {
			if key := suggestionsOwner(inputValue); key != "" && key != m.currentSuggestionsKey {
				m.currentSuggestionsKey = key
				cmd = tea.Batch(cmd, m.client.fetchModuleSuggestions(key))
			}
		}
	}
	return m, cmd
}

func (m model) View() tea.View {
	if m.err != nil {
		return tea.NewView(fmt.Sprintf("error: %v", m.err))
	}
	var view string
	switch m.state {
	case modelStateLoadingModules:
		view = m.spinner.View() + " Loading modules"
	case modelStateLoadingCommits:
		view = m.spinner.View() + " Loading commits"
	case modelStateLoadingCommitFileContents:
		view = m.spinner.View() + " Loading commit file contents"
	case modelStateLoadingReference:
		view = m.spinner.View() + " Loading reference"
	case modelStateBrowsingModules:
		if len(m.currentModules) == 0 {
			view += fmt.Sprintf("No modules found for owner; use %s to navigate to another owner", keys.Navigate.Keys())
		} else {
			view += m.moduleList.View()
		}
		view += "\n\n" + m.help.View(m)
	case modelStateBrowsingCommits:
		if len(m.currentCommits) == 0 {
			view += "No commits found for module"
		} else {
			view += m.commitList.View()
		}
		view += "\n\n" + m.help.View(m)
	case modelStateBrowsingCommitContents, modelStateBrowsingCommitFileContents:
		// Render the commit breadcrumb and tab bar as a persistent header.
		commitURL := "https://" + m.remote + "/" + m.currentOwner + "/" + m.currentModule + "/commits/" + m.currentCommitID
		header := breadcrumb(
			m.remote, "https://"+m.remote,
			m.currentOwner, "https://"+m.remote+"/"+m.currentOwner,
			m.currentModule, "https://"+m.remote+"/"+m.currentOwner+"/"+m.currentModule,
			m.currentCommitID[:12], commitURL,
		)
		tabBar := renderTabBar(m.activeCommitTab, m.isDark)

		var contentView string
		switch m.activeCommitTab {
		case commitTabFiles:
			fileViewStyle := lipgloss.NewStyle().Border(lipgloss.RoundedBorder(), true)
			if m.state == modelStateBrowsingCommitFileContents {
				fileViewStyle = fileViewStyle.BorderForeground(colorForeground)
			} else {
				fileViewStyle = fileViewStyle.BorderForeground(colorBackground)
			}
			contentView = lipgloss.JoinHorizontal(
				lipgloss.Top,
				m.commitFilesList.View(),
				fileViewStyle.Render(m.fileViewport.View()),
			)
		case commitTabLabels:
			if m.loadingLabels {
				contentView = m.spinner.View() + " Loading labels"
			} else if len(m.currentLabels) == 0 {
				contentView = "No labels found for module"
			} else {
				contentView = m.labelsList.View()
			}
		case commitTabDeps:
			if m.loadingDeps {
				contentView = m.spinner.View() + " Loading dependency graph"
			} else if m.depsErr != nil {
				contentView = lipgloss.NewStyle().Foreground(colorError).Render("Error loading dependencies: " + m.depsErr.Error())
			} else {
				contentView = m.depsStatusView() + "\n" + m.depsTree.View()
			}
		case commitTabDocs:
			if m.loadingDocs {
				contentView = m.spinner.View() + " Compiling docs"
			} else if m.docsErr != nil {
				contentView = lipgloss.NewStyle().Foreground(colorError).Render("Error compiling docs: " + m.docsErr.Error())
			} else if m.compiledDocs == nil {
				contentView = "No proto files found"
			} else if len(m.docsList.Items()) == 0 {
				contentView = "No services, messages, or enums found"
			} else {
				docsViewStyle := lipgloss.NewStyle().Border(lipgloss.RoundedBorder(), true)
				if m.state == modelStateBrowsingCommitFileContents {
					docsViewStyle = docsViewStyle.BorderForeground(colorForeground)
				} else {
					docsViewStyle = docsViewStyle.BorderForeground(colorBackground)
				}
				contentView = lipgloss.JoinHorizontal(
					lipgloss.Top,
					m.docsList.View(),
					docsViewStyle.Render(m.docsViewport.View()),
				)
				// The search row is reserved in resize whether or not the
				// search is open, so render it either way.
				searchView := ""
				if m.docsSearchActive {
					searchView = "/" + m.docsSearchInput.View()
				}
				contentView += "\n" + searchView
			}
		}

		view = header + "\n" + tabBar + "\n" + contentView
		view += "\n\n" + m.help.View(m)
	case modelStateNavigating:
		header := "Navigate to owner or reference (e.g., owner/module or owner/module:ref)"
		borderColor := colorForeground
		var errView string
		if m.navigateInput.Err != nil {
			borderColor = colorError
			errView = "\n\n" + lipgloss.NewStyle().
				Foreground(colorError).
				Render(m.navigateInput.Err.Error())
		} else if m.navigateErr != nil {
			borderColor = colorError
			errView = "\n\n" + lipgloss.NewStyle().
				Foreground(colorError).
				Render(m.navigateErr.Error())
		}
		inputView := lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(borderColor).
			Render(m.navigateInput.View())
		view = header + "\n\n" + inputView + errView + "\n\n" + m.help.View(m)
	default:
		return tea.NewView(fmt.Sprintf("unaccounted state: %v", m.state))
	}
	v := tea.NewView(view)
	v.AltScreen = true
	if !m.quitting {
		v.ProgramResume = &tea.ProgramResume{Args: m.resumeArgs()}
	}
	return v
}

type errMsg struct{ err error }

type navigateSuggestionsMsg []string

// For messages that contain errors it's often handy to also implement the
// error interface on the message.
func (e errMsg) Error() string { return e.err.Error() }

// getTokenFromNetrc returns the token for the remote in the ~/.netrc file, if it exists.
func getTokenFromNetrc(remote string) (string, error) {
	currentUser, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("getting current user: %s", err)
	}
	netrcPath := filepath.Join(currentUser.HomeDir, ".netrc")
	// Give up if we can't stat the netrcPath.
	if _, err := os.Stat(netrcPath); err != nil {
		return "", nil
	}
	parsedNetrc, err := netrc.Parse(netrcPath)
	if err != nil {
		return "", fmt.Errorf("parsing netrc: %s", err)
	}
	netrcRemote := parsedNetrc.Machine(remote)
	if netrcRemote == nil {
		// We don't have the remote in the .netrc; abort.
		return "", nil
	}
	token := netrcRemote.Get("password")
	return token, nil
}

func highlightFile(filename, fileContents string, isDark bool, width int) (string, error) {
	// There are only a few filetypes that can actually exist in a module:
	// - LICENSE
	// - Documentation files (markdown)
	// - protobuf
	// Ref: https://buf.build/bufbuild/registry/docs/main:buf.registry.module.v1#buf.registry.module.v1.FileType
	// Fallback is for LICENSE files.
	if lexers.Match(filename) == lexers.Get("markdown") {
		return renderMarkdown(fileContents, isDark, width)
	}
	lexer := cmp.Or(lexers.Match(filename), lexers.Fallback)
	style := codeStyleLight
	if isDark {
		style = codeStyleDark
	}
	// TODO: This seemingly works on my terminal, but we may need
	// to select a different one based on terminal type.
	formatter := cmp.Or(formatters.Get(chromaFormatter), formatters.Fallback)
	iterator, err := lexer.Tokenise(fileContents)
	if err != nil {
		return "", fmt.Errorf("tokenizing file: %w", err)
	}
	var buffer bytes.Buffer
	if err := formatter.Format(&buffer, style, iterator); err != nil {
		return "", fmt.Errorf("formatting file: %w", err)
	}
	return buffer.String(), nil
}

func renderMarkdown(content string, isDark bool, width int) (string, error) {
	style := glamour.WithStandardStyle("light")
	if isDark {
		style = glamour.WithStandardStyle("dark")
	}
	r, err := glamour.NewTermRenderer(
		style,
		glamour.WithWordWrap(width),
		glamour.WithChromaFormatter(chromaFormatter),
	)
	if err != nil {
		return "", fmt.Errorf("creating markdown renderer: %w", err)
	}
	output, err := r.Render(content)
	if err != nil {
		return "", fmt.Errorf("rendering markdown: %w", err)
	}
	return output, nil
}

// suggestionsOwner returns the owner name to fetch module suggestions for
// given the current navigate input value. Returns an empty string if the
// owner cannot yet be determined from the input.
func suggestionsOwner(input string) string {
	slashCount := strings.Count(input, "/")
	if slashCount == 0 {
		return ""
	}
	parts := strings.SplitN(input, "/", 3)
	if slashCount == 1 {
		// "owner/..." — if the first segment looks like a remote (has a dot),
		// we need another slash before we can determine the owner.
		if strings.Contains(parts[0], ".") {
			return ""
		}
		return parts[0]
	}
	// "a/b/..." — if a looks like a remote, b is the owner.
	if strings.Contains(parts[0], ".") {
		return parts[1]
	}
	return parts[0]
}

// labelSuggestionsModule returns "owner/module" when the input contains a
// colon and we should fetch label suggestions for that module. Returns an
// empty string if the module cannot yet be determined.
func labelSuggestionsModule(input string) string {
	moduleRef, _, ok := strings.Cut(input, ":")
	if !ok {
		return ""
	}
	slashCount := strings.Count(moduleRef, "/")
	if slashCount == 0 {
		return ""
	}
	parts := strings.SplitN(moduleRef, "/", 3)
	if slashCount == 1 {
		// "owner/module:..." — if the first segment looks like a remote, we
		// need another slash before we can determine the module.
		if strings.Contains(parts[0], ".") {
			return ""
		}
		return moduleRef
	}
	// "remote/owner/module:..." — if the first segment looks like a remote,
	// the module ref is the second and third segments.
	if strings.Contains(parts[0], ".") {
		return parts[1] + "/" + parts[2]
	}
	return parts[0] + "/" + parts[1]
}

func parseReference(reference string) (remote string, resourceRef *modulev1.ResourceRef_Name, err error) {
	if reference == "" {
		// Empty reference is fine.
		return "", nil, nil
	}
	slashCount := strings.Count(reference, "/")
	if slashCount != 1 && slashCount != 2 {
		return "", nil, fmt.Errorf("expecting reference of form {<remote>/}<owner>/<module>{:<ref>}, got %s", reference)
	}
	if strings.Count(reference, ":") > 1 {
		return "", nil, fmt.Errorf(`expecting reference of form {<remote>/}<owner>/<module>{:<ref>}, got multiple ":" in %s`, reference)
	}
	first, reference, hasReference := strings.Cut(reference, ":")
	if slashCount == 2 {
		var rest string
		var valid bool
		remote, rest, valid = strings.Cut(first, "/")
		if !valid {
			panic(fmt.Errorf("strings.Cut should be valid after check"))
		}
		first = rest
	}
	owner, module, valid := strings.Cut(first, "/")
	// There must be a "/", regardless of anything else.
	if !valid {
		// We know this is true, from the check above.
		panic(fmt.Errorf("strings.Cut should be valid after check"))
	}
	moduleRef := &modulev1.ResourceRef_Name{
		Owner:  owner,
		Module: module,
	}
	// Not sure this needs to be separate, but we'll do it anyway.
	if hasReference {
		moduleRef.Child = &modulev1.ResourceRef_Name_Ref{
			Ref: reference,
		}
	}
	if err := protovalidate.Validate(moduleRef); err != nil {
		return "", nil, fmt.Errorf("validating reference: %w", err)
	}
	// TODO: Validate remote
	// TODO: Can we use protovalidate/cel-go for this?
	return remote, moduleRef, nil
}

// updateFileView updates the file viewport with highlighted content for the given file.
// If highlighting fails, the raw file content is shown as a fallback.
func (m *model) updateFileView(file *modulev1.File) {
	highlighted, err := highlightFile(file.Path, string(file.Content), m.isDark, m.fileViewport.Width())
	if err != nil {
		m.fileViewport.SetContent(string(file.Content))
		return
	}
	m.fileViewport.SetContent(highlighted)
}

// buildBrowserURL constructs a URL for the browser based on the current context.
// resourceType should be "module", "tree", or "file".
func (m *model) buildBrowserURL(resourceType string, resourcePath string) string {
	base := "https://" + m.remote + "/" + m.currentOwner + "/" + m.currentModule
	switch resourceType {
	case "module":
		return "https://" + m.remote + "/" + m.currentOwner + "/" + resourcePath
	case "tree":
		return base + "/commits/" + resourcePath
	case "file":
		return base + "/file/" + m.currentCommitID + ":" + resourcePath
	}
	return ""
}

// activeListIsFiltering returns true when the list visible in the current state
// is actively being filtered by the user.
func (m model) activeListIsFiltering() bool {
	switch m.state {
	case modelStateBrowsingModules:
		return m.moduleList.FilterState() == list.Filtering
	case modelStateBrowsingCommits:
		return m.commitList.FilterState() == list.Filtering
	case modelStateBrowsingCommitContents:
		if m.activeCommitTab == commitTabFiles {
			return m.commitFilesList.FilterState() == list.Filtering
		}
		if m.activeCommitTab == commitTabLabels {
			return m.labelsList.FilterState() == list.Filtering
		}
		if m.activeCommitTab == commitTabDocs {
			return m.docsList.FilterState() == list.Filtering
		}
	}
	return false
}

// loadTabIfNeeded fires any data-fetching command required by the newly active tab.
// Height each view spends on chrome the component doesn't draw itself.
const (
	// listChromeHeight is the blank line and help bar under a top-level list.
	listChromeHeight = 5
	// commitTabChromeHeight adds the breadcrumb and tab bar that every commit
	// content tab is drawn beneath.
	commitTabChromeHeight = listChromeHeight + 2
	// borderSize is what a rounded border costs a pane, per dimension.
	borderSize = 2
	// depsStatusHeight is the deps tab's status bar: its line, plus the list
	// style's bottom padding.
	depsStatusHeight = 2
	// docsSearchHeight is the docs tab's search input. It's reserved whether
	// or not the search is open, so opening it doesn't reflow the docs.
	docsSearchHeight = 1
)

// resize lays out every component for a terminal of this size. Each commit
// content tab fills the same box -- full width, commitTabChromeHeight rows
// short of the terminal -- and anything drawn inside a border or beneath a
// status line pays for that out of its own share, so the tabs stay the same
// size as each other and none of them overruns the help bar.
func (m *model) resize(width, height int) {
	m.help.SetWidth(width)

	m.moduleList.SetHeight(height - listChromeHeight)
	m.moduleList.SetWidth(width)
	m.commitList.SetHeight(height - listChromeHeight)
	m.commitList.SetWidth(width)

	contentHeight := height - commitTabChromeHeight
	m.commitFilesList.SetHeight(contentHeight)
	m.commitFilesList.SetWidth(width / 2)
	m.fileViewport.SetHeight(contentHeight - borderSize)
	m.fileViewport.SetWidth(width/2 - borderSize)
	m.labelsList.SetHeight(contentHeight)
	m.labelsList.SetWidth(width)
	m.docsList.SetHeight(contentHeight)
	m.docsList.SetWidth(width / 3)
	m.docsViewport.SetHeight(contentHeight - borderSize - docsSearchHeight)
	m.docsViewport.SetWidth(width*2/3 - borderSize)
	m.depsTree.SetSize(width, contentHeight-depsStatusHeight)

	m.navigateInput.SetWidth(min(width, 50))
}

// applyStyles restyles every component for a light or dark background. It
// runs once at startup with defaultIsDark and again for real if the terminal
// answers the background color query -- some (tmux) never do, and the app has
// to look right there too.
func (m *model) applyStyles(isDark bool) {
	m.isDark = isDark
	m.help.Styles = helpStyles(isDark)
	m.listStyles = listStyles(isDark)
	m.listItemStyles = listItemStyles(isDark)

	m.moduleList.Styles = m.listStyles
	m.commitList.Styles = m.listStyles
	m.commitFilesList.Styles = m.listStyles
	m.labelsList.Styles = m.listStyles
	m.docsList.Styles = m.listStyles

	{
		delegate := list.NewDefaultDelegate()
		delegate.Styles = m.listItemStyles
		delegate.ShowDescription = true
		m.moduleList.SetDelegate(delegate)
	}
	{
		delegate := list.NewDefaultDelegate()
		delegate.Styles = m.listItemStyles
		m.commitList.SetDelegate(delegate)
	}
	{
		delegate := list.NewDefaultDelegate()
		delegate.Styles = m.listItemStyles
		delegate.ShowDescription = false
		delegate.SetSpacing(0)
		m.commitFilesList.SetDelegate(delegate)
	}
	{
		delegate := list.NewDefaultDelegate()
		delegate.Styles = m.listItemStyles
		m.labelsList.SetDelegate(delegate)
	}
	{
		delegate := list.NewDefaultDelegate()
		delegate.Styles = m.listItemStyles
		m.docsList.SetDelegate(delegate)
	}

	m.depsTree.SetStyles(depsTreeStyles(isDark))
}

// setDepsStatus shows text in the deps tab's status bar and returns the cmd
// that clears it once it has had its lifetime, mirroring how a list retires
// the messages from list.Model.NewStatusMessage.
func (m *model) setDepsStatus(text string) tea.Cmd {
	m.depsStatus = text
	m.depsStatusSeq++
	seq := m.depsStatusSeq
	return tea.Tick(depsStatusLifetime, func(time.Time) tea.Msg {
		return depsStatusExpiredMsg{seq: seq}
	})
}

// depsStatusView renders the deps tab's status bar: the dependency count,
// temporarily replaced by the result of the last yank/browse. It reuses the
// list styles so it reads identically to the "N commits" bar the other tabs
// draw above their content.
func (m model) depsStatusView() string {
	// Take the list status bar's color, but pin its geometry rather than
	// inheriting it: the tree's height budget assumes this is exactly two
	// lines, and m.listStyles is only populated once the terminal answers
	// the background-color query -- which some (tmux) never do, leaving the
	// zero style and a one-line bar.
	style := m.listStyles.StatusBar.Padding(0, 0, 1, 2).MaxWidth(m.depsTree.Width())
	switch {
	case m.depsStatus != "":
		return style.Render(m.depsStatus)
	case m.depsCount == 0:
		return style.Render(m.listStyles.StatusEmpty.Render("No dependencies"))
	case m.depsCount == 1:
		return style.Render("1 dependency")
	default:
		return style.Render(fmt.Sprintf("%d dependencies", m.depsCount))
	}
}

func (m *model) loadTabIfNeeded() tea.Cmd {
	if m.activeCommitTab == commitTabLabels && len(m.currentLabels) == 0 && !m.loadingLabels {
		m.loadingLabels = true
		return m.client.listLabels(m.currentOwner, m.currentModule)
	}
	if m.activeCommitTab == commitTabDeps && !m.depsLoaded && !m.loadingDeps && m.depsErr == nil {
		m.loadingDeps = true
		return m.client.getDeps(m.currentCommitID, m.remote)
	}
	return nil
}

// resetDocsSearch clears any active search results, e.g. because the
// underlying content changed (a new compile, or switching packages) or the
// search was cancelled.
func (m *model) resetDocsSearch() {
	m.docsMatches = nil
	m.docsMatchIdx = -1
}

// jumpToDocsMatch scrolls docsViewport so the match at docsMatches[docsMatchIdx]
// is visible, with a few lines of leading context, doing nothing if
// docsMatchIdx is out of range.
func (m *model) jumpToDocsMatch() {
	if m.docsMatchIdx < 0 || m.docsMatchIdx >= len(m.docsMatches) {
		return
	}
	line := docsMatchLine(m.docsViewport.GetContent(), m.docsMatches[m.docsMatchIdx][0])
	m.docsViewport.SetYOffset(max(0, line-3))
}

// docsSearchMatches finds every case-insensitive occurrence of query in the
// ANSI-stripped rendering of content, returning byte-offset ranges in that
// stripped text (see docsMatchLine for turning one into a scroll target).
func docsSearchMatches(content, query string) [][]int {
	if query == "" {
		return nil
	}
	re, err := regexp.Compile("(?i)" + regexp.QuoteMeta(query))
	if err != nil {
		return nil
	}
	return re.FindAllStringIndex(ansi.Strip(content), -1)
}

// docsMatchLine returns the 0-indexed line number containing byte offset
// (as returned by docsSearchMatches) in the ANSI-stripped rendering of
// content, by counting newlines up to that point.
func docsMatchLine(content string, byteOffset int) int {
	return strings.Count(ansi.Strip(content)[:byteOffset], "\n")
}

// resumeArgs returns the command that reopens the module or commit m shows.
func (m model) resumeArgs() []string {
	args := []string{m.executable, "-remote", m.remote}
	state := m.state
	if state == modelStateNavigating {
		state = m.previousState
	}
	if m.currentOwner == "" || m.currentModule == "" {
		return args
	}
	moduleRef := m.currentOwner + "/" + m.currentModule
	switch state {
	case modelStateBrowsingCommits:
		return append(args, "-r", moduleRef)
	case modelStateBrowsingCommitContents, modelStateBrowsingCommitFileContents, modelStateLoadingCommitFileContents:
		return append(args, "-r", moduleRef+":"+m.currentCommitID)
	}
	return args
}
