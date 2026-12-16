import SwiftUI

/// Offline-first inspection list: create one with no signal, shoot per-suite
/// groups, sync when connectivity returns. Mirrors the web app's blank inspection.
struct InspectionsView: View {
    @EnvironmentObject private var appState: AppState
    @ObservedObject private var store = InspectionStore.shared
    @State private var showNew = false

    var body: some View {
        NavigationStack {
            List {
                if store.drafts.isEmpty {
                    ContentUnavailableView("No inspections yet",
                                           systemImage: "checklist",
                                           description: Text("Start one — it works fully offline."))
                }
                ForEach(store.drafts) { draft in
                    NavigationLink(value: draft.id) { row(draft) }
                        .deleteDisabled(!store.canDelete(draft))   // swipe-to-delete synced drafts only
                }
                .onDelete { offsets in
                    for id in offsets.map({ store.drafts[$0].id }) { store.deleteDraft(id) }
                }
            }
            .navigationTitle("Inspections")
            .navigationDestination(for: UUID.self) { id in
                if let draft = store.drafts.first(where: { $0.id == id }) {
                    InspectionConductView(draftID: draft.id)
                }
            }
            .toolbar {
                ToolbarItem(placement: .topBarTrailing) {
                    Button { showNew = true } label: { Image(systemName: "plus") }
                }
                ToolbarItem(placement: .topBarLeading) {
                    if store.drafts.contains(where: { !$0.synced }) {
                        Button {
                            Task { for d in store.drafts where !d.synced { await store.sync(d.id, manual: true) } }
                        } label: {
                            if store.syncing { ProgressView() } else { Label("Sync", systemImage: "arrow.triangle.2.circlepath") }
                        }
                        .disabled(store.syncing)
                    }
                }
            }
            .sheet(isPresented: $showNew) {
                NewInspectionSheet { property, unit in
                    _ = store.createDraft(property: property, unit: unit,
                                          inspector: appState.workerName.isEmpty ? "Inspector" : appState.workerName)
                }
            }
        }
    }

    private func row(_ draft: InspectionDraft) -> some View {
        VStack(alignment: .leading, spacing: 3) {
            Text(draft.propertyName).font(.headline)
            HStack(spacing: 8) {
                if let s = draft.suite { Label(s, systemImage: "door.left.hand.closed").font(.caption) }
                Text("\(draft.photoCount) photo\(draft.photoCount == 1 ? "" : "s")").font(.caption).foregroundStyle(.secondary)
                Spacer()
                if draft.failedCount > 0 {
                    Label("\(draft.failedCount) failed", systemImage: "exclamationmark.triangle.fill").font(.caption2).foregroundStyle(.red)
                } else if draft.synced {
                    Label("Synced", systemImage: "checkmark.icloud").font(.caption2).foregroundStyle(.green)
                } else if store.isSyncing(draft.id) {
                    Label("Syncing", systemImage: "arrow.triangle.2.circlepath").font(.caption2).foregroundStyle(Theme.teal)
                } else {
                    Label("Offline", systemImage: "icloud.slash").font(.caption2).foregroundStyle(.orange)
                }
            }
        }
        .padding(.vertical, 2)
    }
}

/// Pick property + suite for a new inspection.
struct NewInspectionSheet: View {
    var onCreate: (Property, Unit?) -> Void
    @Environment(\.dismiss) private var dismiss
    @StateObject private var propStore = PropertyStore()
    @State private var property: Property?
    @State private var unit: Unit?

    var body: some View {
        NavigationStack {
            Form {
                Picker("Property", selection: $property) {
                    Text("— Select —").tag(Property?.none)
                    ForEach(propStore.properties) { p in
                        Text((p.prospect ? "⟡ " : "") + p.name).tag(Property?.some(p))
                    }
                }
                .onChange(of: property) { _, p in unit = nil; Task { await propStore.loadUnits(for: p) } }

                if property != nil {
                    Picker("Suite", selection: $unit) {
                        Text("— Whole property —").tag(Unit?.none)
                        ForEach(propStore.units) { u in Text(u.label).tag(Unit?.some(u)) }
                    }
                }
                if let err = propStore.error {
                    Text(err).font(.footnote).foregroundStyle(propStore.properties.isEmpty ? .red : .secondary)
                }
            }
            .navigationTitle("New Inspection")
            .task { await propStore.loadProperties() }
            .toolbar {
                ToolbarItem(placement: .cancellationAction) { Button("Cancel") { dismiss() } }
                ToolbarItem(placement: .confirmationAction) {
                    Button("Start") { if let property { onCreate(property, unit); dismiss() } }
                        .disabled(property == nil)
                }
            }
        }
    }
}
