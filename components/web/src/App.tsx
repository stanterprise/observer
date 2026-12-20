import { BrowserRouter, Navigate, Routes, Route } from "react-router-dom";
import { Layout } from "./components/Layout";

import {
  TestRunDetailPage,
  TestRunTimelinePage,
  TestDetailPage,
  TestTrendsPage,
  MarkerStatsPage,
  FiltersPage,
  TestMapPage,
  RawMessagesPage,
  RawMessagesRunsPage,
  StyleGuidePage,
  ExplorePage,
  ProjectsPage,
  ProjectDetailPage,
  MetricDetailPage,
  ScorecardsPage,
  DashboardPage,
} from "./pages";

function App() {
  return (
    <BrowserRouter>
      <Routes>
        <Route path="/" element={<Layout />}>
          <Route index element={<DashboardPage />} />
          <Route path="explore" element={<ExplorePage />} />
          <Route path="runs">
            <Route index element={<Navigate to="/explore" replace />} />
            <Route path="raw-messages" element={<RawMessagesRunsPage />} />
            <Route path=":runId" element={<TestRunDetailPage />} />
            <Route path=":runId/timeline" element={<TestRunTimelinePage />} />
            <Route path=":runId/map" element={<TestMapPage />} />
            <Route path=":runId/tests/:testId" element={<TestDetailPage />} />
            <Route path=":runId/raw-messages" element={<RawMessagesPage />} />
          </Route>
          <Route path="tests/:testId/trends" element={<TestTrendsPage />} />
          <Route path="filters" element={<FiltersPage />} />
          <Route path="projects" element={<ProjectsPage />} />
          <Route path="projects/:projectId" element={<ProjectDetailPage />} />
          <Route path="metrics/:metricId" element={<MetricDetailPage />} />
          <Route path="scorecards" element={<ScorecardsPage />} />
          <Route path="markers" element={<Navigate to="/filters" replace />} />
          <Route path="style-guide" element={<StyleGuidePage />} />
          <Route path="markers/stats" element={<MarkerStatsPage />} />
        </Route>
      </Routes>
    </BrowserRouter>
  );
}

export default App;
