import { BrowserRouter, Navigate, Routes, Route } from "react-router-dom";
import { Layout } from "./components/Layout";

import {
  TestRunDetailPage,
  TestRunTimelinePage,
  TestDetailPage,
  TestRunsPage,
  TestTrendsPage,
  MarkerStatsPage,
  FiltersPage,
  TestMapPage,
  RawMessagesPage,
  RawMessagesRunsPage,
  StyleGuidePage,
  ExplorePage,
} from "./pages";

function App() {
  return (
    <BrowserRouter>
      <Routes>
        <Route path="/" element={<Layout />}>
          <Route index element={<TestRunsPage />} />
          <Route path="explore" element={<ExplorePage />} />
          <Route path="runs">
            <Route index element={<TestRunsPage />} />
            <Route path="raw-messages" element={<RawMessagesRunsPage />} />
            <Route path=":runId" element={<TestRunDetailPage />} />
            <Route path=":runId/timeline" element={<TestRunTimelinePage />} />
            <Route path=":runId/map" element={<TestMapPage />} />
            <Route path=":runId/tests/:testId" element={<TestDetailPage />} />
            <Route path=":runId/raw-messages" element={<RawMessagesPage />} />
          </Route>
          <Route path="tests/:testId/trends" element={<TestTrendsPage />} />
          <Route path="filters" element={<FiltersPage />} />
          <Route path="markers" element={<Navigate to="/filters" replace />} />
          <Route path="style-guide" element={<StyleGuidePage />} />
          <Route path="markers/stats" element={<MarkerStatsPage />} />
        </Route>
      </Routes>
    </BrowserRouter>
  );
}

export default App;
