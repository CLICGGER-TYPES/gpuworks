import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { Combobox, ComboboxContent, ComboboxEmpty, ComboboxInput, ComboboxItem, ComboboxList } from "@/components/ui/combobox";
import { searchSettings, type SearchHit, type SearchItem } from "./settingsSearch";

/**
 * SettingsSearch finds a settings card by its title, where it is, or a field
 * on it, and opens it: picking a result calls onPick with the card's fragment.
 */
export default function SettingsSearch({ items, onPick }: { items: readonly SearchItem[]; onPick: (anchor: string) => void }) {
  const { t } = useTranslation("settings");
  const [query, setQuery] = useState("");
  const hits = useMemo(() => searchSettings(items, query), [items, query]);
  return (
    <Combobox<SearchHit>
      items={hits}
      filteredItems={hits}
      filter={null}
      inputValue={query}
      onInputValueChange={setQuery}
      value={null}
      autoHighlight
      itemToStringLabel={(hit) => hit.item.title}
      itemToStringValue={(hit) => hit.item.anchor}
      onValueChange={(hit) => {
        if (!hit) return;
        setQuery("");
        onPick(hit.item.anchor);
      }}
    >
      <ComboboxInput aria-label={t("page.search.label")} placeholder={t("page.search.placeholder")} showTrigger={false} inputClassName="placeholder:text-fg-subtle/60" />
      {query.trim() !== "" && (
        <ComboboxContent className="min-w-80">
          <ComboboxEmpty>{t("page.search.empty")}</ComboboxEmpty>
          <ComboboxList>
            {(hit: SearchHit) => (
              <ComboboxItem key={hit.item.anchor} value={hit} className="h-auto py-1.5">
                <span className="flex min-w-0 flex-col">
                  <span className="truncate text-fg-default">{hit.item.title}</span>
                  <span className="truncate text-label text-fg-subtle">
                    {hit.item.path.join(" › ")}
                    {hit.term && ` · ${t("page.search.has", { term: hit.term })}`}
                  </span>
                </span>
              </ComboboxItem>
            )}
          </ComboboxList>
        </ComboboxContent>
      )}
    </Combobox>
  );
}
