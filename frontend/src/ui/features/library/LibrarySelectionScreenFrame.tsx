import type { ReactNode } from "react";
import { catalogueStyles } from "./catalogueStyles";
import {
  LibrarySelectionDockContent,
  type LibrarySelectionDockModel,
} from "./LibrarySelectionDockContent";
import {
  LibrarySelectionPreviewView,
  type LibrarySelectionPreviewViewProps,
} from "./LibrarySelectionPreviewView";

export function LibrarySelectionScreenFrame({
  children,
  dockSpace = true,
  dock,
  preview,
}: {
  children: ReactNode;
  dockSpace?: boolean;
  dock: LibrarySelectionDockModel;
  preview?: LibrarySelectionPreviewViewProps;
}) {
  return (
    <section className={dockSpace ? catalogueStyles.dockScreen : undefined}>
      {children}
      <LibrarySelectionDockContent {...dock} />
      {preview && <LibrarySelectionPreviewView {...preview} />}
    </section>
  );
}
